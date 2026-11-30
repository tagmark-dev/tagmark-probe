package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	modelKey     = "sk-test-model-key-0001"
	fieldmarkKey = "fmk_test-fieldmark-key"
	canaryURL    = "https://abcdefghijklmnopqrstuvwxyz.canary.test/"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestParseRoutes(t *testing.T) {
	keys := env(map[string]string{"A_KEY": modelKey, "B_KEY": "other"})
	got, err := ParseRoutes(`
		# the provider itself, then a gateway with a tenant path
		https://api.anthropic.com claude-haiku-4-5 A_KEY
		https://Gateway.Example.com:8443/tenant/s3cret/anthropic/ vendor/claude-haiku B_KEY bearer
	`, keys)
	if err != nil || len(got) != 2 {
		t.Fatalf("routes = %v, %v", got, err)
	}
	a, b := got[0], got[1]
	if a.Provider != "anthropic" || a.BaseURL != "https://api.anthropic.com" || a.Endpoint != "https://api.anthropic.com/v1/messages" || a.Key != modelKey || a.Bearer {
		t.Errorf("anthropic route = %+v", a)
	}
	if b.Provider != "custom" || b.BaseURL != "https://gateway.example.com:8443" || b.Endpoint != "https://gateway.example.com:8443/tenant/s3cret/anthropic/v1/messages" || !b.Bearer {
		t.Errorf("gateway route = %+v", b)
	}

	for name, text := range map[string]string{
		"plain http":           "http://gateway.example.com m A_KEY",
		"credentials in URL":   "https://user:pw@gateway.example.com m A_KEY",
		"query":                "https://gateway.example.com/?key=s3cret m A_KEY",
		"the key itself":       "https://gateway.example.com m sk-ant-api03-abc",
		"empty key variable":   "https://gateway.example.com m NO_SUCH_KEY",
		"no model":             "https://gateway.example.com A_KEY",
		"unknown fourth field": "https://gateway.example.com m A_KEY basic",
		"same host twice":      "https://gateway.example.com/a m A_KEY\nhttps://gateway.example.com/b m A_KEY",
	} {
		_, err := ParseRoutes(text, keys)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		// An error is printed in a CI log: it must not hold the URL or a key.
		for _, bad := range []string{"s3cret", "pw@", "sk-ant", modelKey, "gateway.example.com"} {
			if strings.Contains(err.Error(), bad) {
				t.Errorf("%s: the error holds %q: %v", name, bad, err)
			}
		}
	}
}

func TestConfigSpendCapStopsBeforeAnyRequest(t *testing.T) {
	base := map[string]string{
		"FIELDMARK_API_URL": "https://api.fieldmark.example", "FIELDMARK_API_KEY": fieldmarkKey, "A_KEY": modelKey,
		"FIELDMARK_PROBE_ROUTES":       "https://one.example m A_KEY\nhttps://two.example m A_KEY",
		"FIELDMARK_PROBE_MAX_REQUESTS": "1",
		"GITHUB_SERVER_URL":            "https://github.com", "GITHUB_REPOSITORY": "acme/widgets",
		"GITHUB_RUN_ID": "77", "GITHUB_RUN_ATTEMPT": "2",
	}
	if _, err := configFromEnv(env(base)); err == nil || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("two routes with max-requests 1: %v", err)
	}
	base["FIELDMARK_PROBE_MAX_REQUESTS"] = ""
	cfg, err := configFromEnv(env(base))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxRequests != 10 || cfg.Repo != "github.com/acme/widgets" || cfg.Run != "77/2" {
		t.Errorf("config = %+v", cfg)
	}
	for name, change := range map[string][2]string{
		"plain http API":  {"FIELDMARK_API_URL", "http://api.fieldmark.example"},
		"API with a path": {"FIELDMARK_API_URL", "https://api.fieldmark.example/v1"},
		"no API key":      {"FIELDMARK_API_KEY", ""},
		"no routes":       {"FIELDMARK_PROBE_ROUTES", "# none"},
		"zero requests":   {"FIELDMARK_PROBE_MAX_REQUESTS", "0"},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		m[change[0]] = change[1]
		if _, err := configFromEnv(env(m)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// fakes stands in for Fieldmark's API and for one model route.
type fakes struct {
	mu        sync.Mutex
	mints     []map[string]any
	results   []map[string]any
	toAPI     []http.Header
	toRoute   []http.Header
	prompts   []string
	routeCode int
	redirect  string
}

func (f *fakes) api() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.toAPI = append(f.toAPI, r.Header.Clone())
		switch r.URL.Path {
		case "/v1/canaries":
			f.mints = append(f.mints, body)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"11111111-2222-3333-4444-555555555555","kind":"probe","url":"`+canaryURL+`"}`)
		case "/v1/probes":
			f.results = append(f.results, body)
			io.WriteString(w, `{"unprobed_routes":[{"provider":"bedrock","base_url":"bedrock://default"}]}`)
		default:
			http.NotFound(w, r)
		}
	})
}

func (f *fakes) route() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := io.ReadAll(r.Body)
		f.toRoute = append(f.toRoute, r.Header.Clone())
		f.prompts = append(f.prompts, r.URL.Path+" "+string(b))
		if f.redirect != "" {
			http.Redirect(w, r, f.redirect, http.StatusTemporaryRedirect)
			return
		}
		if f.routeCode != 0 {
			http.Error(w, `{"type":"error"}`, f.routeCode)
			return
		}
		// A model that repeats the canary: the answer must not be printed.
		io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"ok `+canaryURL+`"}]}`)
	})
}

func probeOnce(t *testing.T, f *fakes, bearer bool) (ok bool, out string) {
	t.Helper()
	api, route := httptest.NewServer(f.api()), httptest.NewServer(f.route())
	t.Cleanup(api.Close)
	t.Cleanup(route.Close)
	line := route.URL + "/tenant/s3cret claude-haiku-4-5 A_KEY"
	if bearer {
		line += " bearer"
	}
	cfg, err := configFromEnv(env(map[string]string{
		"FIELDMARK_API_URL": api.URL, "FIELDMARK_API_KEY": fieldmarkKey, "A_KEY": modelKey,
		"FIELDMARK_PROBE_ROUTES": line, "GITHUB_REPOSITORY": "acme/widgets", "GITHUB_RUN_ID": "77", "GITHUB_RUN_ATTEMPT": "1",
	}))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeout = 5 * time.Second
	var buf bytes.Buffer
	ok = run(context.Background(), cfg, &buf)
	return ok, buf.String()
}

// What leaves the runner, and to whom: the model key goes to the route and
// never to Fieldmark; the route's path and the canary go nowhere but the
// route; the log shows neither.
func TestProbeSendsEachThingOnlyWhereItBelongs(t *testing.T) {
	f := &fakes{}
	ok, out := probeOnce(t, f, false)
	if !ok {
		t.Fatalf("probe failed:\n%s", out)
	}
	if len(f.mints) != 1 || len(f.results) != 1 || len(f.toRoute) != 1 {
		t.Fatalf("mints %d, results %d, route requests %d; want one each", len(f.mints), len(f.results), len(f.toRoute))
	}
	probe := f.mints[0]["probe"].(map[string]any)
	if !strings.HasPrefix(probe["base_url"].(string), "http://127.0.0.1:") || probe["provider"] != "custom" ||
		probe["repo"] != "github.com/acme/widgets" || probe["run"] != "77/1" || probe["model"] != "claude-haiku-4-5" || probe["probe_version"] != Version {
		t.Errorf("mint said %v", probe)
	}
	if got := f.results[0]; got["state"] != "sent" || got["http_status"] != float64(200) || got["error"] != "" {
		t.Errorf("result said %v", got)
	}
	api, _ := json.Marshal([]any{f.mints, f.results, f.toAPI})
	for _, bad := range []string{modelKey, "s3cret", "tenant", canaryURL} {
		if bytes.Contains(api, []byte(bad)) {
			t.Errorf("Fieldmark was sent %q", bad)
		}
	}
	if h := f.toRoute[0]; h.Get("x-api-key") != modelKey || h.Get("Authorization") != "" || h.Get("anthropic-version") == "" {
		t.Errorf("route headers = %v", h)
	}
	route, _ := json.Marshal(f.toRoute)
	if bytes.Contains(route, []byte(fieldmarkKey)) {
		t.Error("the route was sent Fieldmark's key")
	}
	if p := f.prompts[0]; !strings.HasPrefix(p, "/tenant/s3cret/v1/messages ") || !strings.Contains(p, canaryURL) ||
		!strings.Contains(p, `"max_tokens":16`) || strings.Contains(p, `"tools"`) {
		t.Errorf("request to the route = %s", p)
	}
	for _, bad := range []string{modelKey, fieldmarkKey, "s3cret", "abcdefghijklmnopqrstuvwxyz", "canary.test"} {
		if strings.Contains(out, bad) {
			t.Errorf("the log holds %q:\n%s", bad, out)
		}
	}
	// A sent canary is not a pass, and the routes left out are named.
	if !strings.Contains(out, "No result yet") || !strings.Contains(out, "bedrock://default") || strings.Contains(strings.ToLower(out), "pass") {
		t.Errorf("log:\n%s", out)
	}
}

func TestProbeBearerKey(t *testing.T) {
	f := &fakes{}
	if ok, out := probeOnce(t, f, true); !ok {
		t.Fatalf("probe failed:\n%s", out)
	}
	if h := f.toRoute[0]; h.Get("Authorization") != "Bearer "+modelKey || h.Get("x-api-key") != "" {
		t.Errorf("route headers = %v", h)
	}
}

// A route that refuses the request, or sends the probe elsewhere, is a test
// error: reported, never a pass, and the job fails.
func TestProbeTestErrors(t *testing.T) {
	elsewhere := &fakes{}
	other := httptest.NewServer(elsewhere.route())
	defer other.Close()
	for name, tc := range map[string]struct {
		f      *fakes
		status float64
		err    string
	}{
		"refused":    {&fakes{routeCode: 401}, 401, ""},
		"redirected": {&fakes{redirect: other.URL + "/v1/messages"}, 307, "redirect"},
	} {
		ok, out := probeOnce(t, tc.f, false)
		if ok {
			t.Errorf("%s: the run succeeded:\n%s", name, out)
		}
		if len(tc.f.results) != 1 || tc.f.results[0]["state"] != "test_error" || tc.f.results[0]["http_status"] != tc.status || tc.f.results[0]["error"] != tc.err {
			t.Errorf("%s: result said %v", name, tc.f.results)
		}
		if !strings.Contains(out, "test error") {
			t.Errorf("%s: log:\n%s", name, out)
		}
	}
	if len(elsewhere.toRoute) != 0 {
		t.Error("the probe followed a redirect and sent the key to another address")
	}
}

// A route is named as sessions name it: without the scheme's own port. The
// request still goes to the path as it was written.
func TestParseRoutesNamesAndPaths(t *testing.T) {
	routes, err := ParseRoutes("https://gw.example.com:443/t/abc%2Fdef/anthropic/ m A_KEY", env(map[string]string{"A_KEY": modelKey}))
	if err != nil {
		t.Fatal(err)
	}
	if r := routes[0]; r.BaseURL != "https://gw.example.com" || r.Endpoint != "https://gw.example.com:443/t/abc%2Fdef/anthropic/v1/messages" {
		t.Errorf("route is %q, sent to a path ending %q", r.BaseURL, r.Endpoint[len(r.Endpoint)-30:])
	}
	if _, err := ParseRoutes("https://gw.example.com:443/a m A_KEY\nhttps://gw.example.com/b m A_KEY", env(map[string]string{"A_KEY": modelKey})); err == nil {
		t.Error("one host with and without its default port was taken as two routes")
	}
}

// Whatever answers at the API address, its text stays out of the log, and a
// listed route is never called "not in this run".
func TestProbeOutputHoldsNoServerTextAndNoListedRoute(t *testing.T) {
	var route *httptest.Server
	mints := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/canaries" && mints == 0:
			mints++
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"11111111-2222-3333-4444-555555555555","url":"`+canaryURL+`"}`)
		case r.URL.Path == "/v1/canaries":
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"echo of /tenant/s3cret"}`)
		default:
			// The first route's answer, made before the second had a canary.
			io.WriteString(w, `{"unprobed_routes":[{"provider":"custom","base_url":"https://second.example"},{"provider":"custom","base_url":"https://other.example"},{"provider":"custom","base_url":"my-gw+v2.x://hyphen.example"},{"provider":"custom","base_url":"https://user:gw-s3cret@old.example/tenant?key=gw-s3cret"},{"provider":"gw-s3cret key","base_url":"https://fine.example"}]}`)
		}
	}))
	route = httptest.NewServer((&fakes{}).route())
	t.Cleanup(api.Close)
	t.Cleanup(route.Close)
	cfg := Config{API: api.URL, APIKey: fieldmarkKey, Timeout: 5 * time.Second, Routes: []Route{
		{BaseURL: "http://first.example", Provider: "custom", Model: "m", KeyEnv: "A_KEY", Key: modelKey, Endpoint: route.URL + "/v1/messages"},
		{BaseURL: "https://second.example", Provider: "custom", Model: "m", KeyEnv: "A_KEY", Key: modelKey, Endpoint: route.URL + "/v1/messages"},
	}}
	var buf bytes.Buffer
	if run(context.Background(), cfg, &buf) {
		t.Error("a run with a failed mint succeeded")
	}
	out := buf.String()
	if strings.Contains(out, "s3cret") || strings.Contains(out, "echo") {
		t.Errorf("the log holds the server's text:\n%s", out)
	}
	_, list, _ := strings.Cut(out, "Not probed:")
	if strings.Contains(list, "second.example") || !strings.Contains(list, "other.example") || !strings.Contains(list, "my-gw+v2.x://hyphen.example") {
		t.Errorf("the closing list:\n%s", list)
	}
	// A name an older service stored with a gateway credential in it is
	// counted, never printed.
	if strings.Contains(out, "gw-s3cret") || strings.Contains(out, "old.example") || !strings.Contains(list, "2 more") {
		t.Errorf("the closing list shows a name that is not a plain address:\n%s", list)
	}
}

// A key pasted where the variable's name belongs can pass for a name. The
// error must say which line and field, and never show what was written.
func TestParseRoutesNeverEchoesTheKeyField(t *testing.T) {
	pasted := "sk_ant_api03_AbCdEf0123456789_pasted_by_mistake"
	_, err := ParseRoutes("https://gateway.example claude-haiku-4-5 "+pasted, func(string) string { return "" })
	if err == nil {
		t.Fatal("a route whose key variable is not set must be refused")
	}
	if strings.Contains(err.Error(), pasted) {
		t.Fatal("the error shows the third field, which can be a key")
	}
	if !strings.Contains(err.Error(), "line 1") || !strings.Contains(err.Error(), "third field") {
		t.Fatalf("the error does not name the line and the field: %v", err)
	}
}
