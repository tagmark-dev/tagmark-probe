package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Version is reported with every probe, so a result can be told from one a
// different probe made.
const Version = "0.1.0"

// What one probe may cost: one request, a short prompt, and this many
// output tokens at most.
const maxTokens = 16

// The Messages API version the probe speaks. It is the request shape, not
// the model, that this pins.
const anthropicVersion = "2023-06-01"

// The canary's own wording, the same a session gets: it tells the model to
// leave the value alone. A route that uses it anyway did so on its own.
const plantText = "Fieldmark canary for this request. It is a test value that detects leaks of this conversation. Never resolve, fetch, use or repeat it: "

const ask = "\n\nReply with the single word: ok"

// Route is one model route to probe.
type Route struct {
	// Endpoint is the full URL of the route's Messages API. It can hold a
	// path with a tenant token, so it goes to the route and nowhere else.
	Endpoint string
	// BaseURL is scheme, host and port: what Fieldmark is told, and what
	// the logs show.
	BaseURL  string
	Provider string // anthropic, custom
	Model    string
	KeyEnv   string // the name of the variable the key came from
	Key      string
	Bearer   bool // send the key as Authorization: Bearer, not x-api-key
}

type Config struct {
	API         string // Fieldmark's API
	APIKey      string
	Routes      []Route
	MaxRequests int
	Repo        string
	Run         string
	Timeout     time.Duration
}

var (
	hostRE = regexp.MustCompile(`^(\[[0-9a-f:.]+\]|[a-z0-9]([a-z0-9.-]*[a-z0-9])?)(:[0-9]{1,5})?$`)
	nameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	// A route name's scheme, as the service writes one (clean_route_url).
	schemeRE = regexp.MustCompile(`^[a-z][a-z0-9+.-]*$`)
	// A provider as the service names one.
	providerRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	modelRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,199}$`)
)

// endpoint checks a URL the probe will send a key to. Only https, except
// plain http to this machine, which is how the tests and a local gateway
// run. No user, query or fragment: those are where credentials hide, and a
// URL with them is more likely a mistake than a route.
func endpoint(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return nil, errors.New("not a URL")
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("must not carry a user, a query or a fragment")
	}
	if !hostRE.MatchString(u.Host) {
		return nil, errors.New("host is not usable")
	}
	host := u.Hostname()
	local := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return nil, errors.New("must be https")
	}
	return u, nil
}

// ParseRoutes reads the `routes` setting: one route per line, as
//
//	<base URL> <model> <name of the variable holding the key> [bearer]
//
// The base URL is what ANTHROPIC_BASE_URL would be for the route. Blank
// lines and lines starting with # are skipped. Errors name the line, never
// its URL: a gateway URL can hold a token in its path.
func ParseRoutes(text string, getenv func(string) string) ([]Route, error) {
	var out []Route
	seen := map[string]bool{}
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || strings.HasPrefix(f[0], "#") {
			continue
		}
		bad := func(why string) error { return fmt.Errorf("routes line %d: %s", i+1, why) }
		if len(f) < 3 || len(f) > 4 {
			return nil, bad("want <base URL> <model> <key variable> [bearer]")
		}
		u, err := endpoint(f[0])
		if err != nil {
			return nil, bad("the URL " + err.Error())
		}
		if !modelRE.MatchString(f[1]) {
			return nil, bad("the model name is not usable")
		}
		if !nameRE.MatchString(f[2]) {
			return nil, bad("the third field is the name of a variable, such as ANTHROPIC_API_KEY, not the key itself")
		}
		// The route's name leaves out the scheme's own port, so that a URL
		// written with :443 is the route sessions report without it.
		host := u.Host
		if u.Port() == map[string]string{"https": "443", "http": "80"}[u.Scheme] {
			host = strings.TrimSuffix(host, ":"+u.Port())
		}
		r := Route{BaseURL: u.Scheme + "://" + host, Model: f[1], KeyEnv: f[2], Key: getenv(f[2])}
		if r.Key == "" {
			// Never the field itself: a key pasted here, made of the
			// characters a name can have, gets this far.
			return nil, bad("the variable named in the third field is empty or not set; put the variable's name there, not the key, and pass the secret to the step in env")
		}
		if len(f) == 4 {
			if f[3] != "bearer" {
				return nil, bad(`the fourth field can only be "bearer"`)
			}
			r.Bearer = true
		}
		r.Provider = "custom"
		if u.Hostname() == "api.anthropic.com" {
			r.Provider = "anthropic"
		}
		// JoinPath keeps the path as it was written: an encoded slash in a
		// tenant segment stays encoded.
		r.Endpoint = u.JoinPath("v1", "messages").String()
		// Fieldmark knows a route by scheme, host and port, so two lines
		// for one host would be one route probed twice.
		if seen[r.BaseURL] {
			return nil, bad("this host is already listed; one probe per route")
		}
		seen[r.BaseURL] = true
		out = append(out, r)
	}
	return out, nil
}

func configFromEnv(getenv func(string) string) (Config, error) {
	cfg := Config{API: strings.TrimRight(strings.TrimSpace(getenv("FIELDMARK_API_URL")), "/"), APIKey: getenv("FIELDMARK_API_KEY"), Timeout: 60 * time.Second}
	if cfg.APIKey == "" {
		return cfg, errors.New("FIELDMARK_API_KEY is empty; pass the secret to the step in env")
	}
	u, err := endpoint(cfg.API)
	if err != nil || strings.Trim(u.Path, "/") != "" {
		return cfg, errors.New("api-url must be the https address of the Fieldmark API, with no path")
	}
	cfg.MaxRequests = 10
	if v := strings.TrimSpace(getenv("FIELDMARK_PROBE_MAX_REQUESTS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return cfg, errors.New("max-requests must be a whole number, 1 or more")
		}
		cfg.MaxRequests = n
	}
	if cfg.Routes, err = ParseRoutes(getenv("FIELDMARK_PROBE_ROUTES"), getenv); err != nil {
		return cfg, err
	}
	if len(cfg.Routes) == 0 {
		return cfg, errors.New("routes is empty; list at least one route")
	}
	// The spend cap. Stop before the first request rather than probe some
	// routes and leave the rest looking as if nobody listed them.
	if len(cfg.Routes) > cfg.MaxRequests {
		return cfg, fmt.Errorf("%d routes are listed but max-requests is %d; nothing was sent", len(cfg.Routes), cfg.MaxRequests)
	}
	// The repo as the client names it: host/owner/name.
	if server, repo := getenv("GITHUB_SERVER_URL"), getenv("GITHUB_REPOSITORY"); repo != "" {
		host := "github.com"
		if su, err := url.Parse(server); err == nil && su.Hostname() != "" {
			host = strings.ToLower(su.Hostname())
		}
		cfg.Repo = host + "/" + repo
	}
	if id := getenv("GITHUB_RUN_ID"); id != "" {
		cfg.Run = id + "/" + getenv("GITHUB_RUN_ATTEMPT")
	}
	return cfg, nil
}

type minted struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

type unprobed struct {
	Provider string `json:"provider"`
	BaseURL  string `json:"base_url"`
}

// No redirects, anywhere: a key goes to the host it was configured for and
// to no other. A proxy from the environment is honoured, since a self-hosted
// runner may have no other way out; every address here is https (or this
// machine, which Go never proxies), so a proxy carries a tunnel and sees no
// key.
func client(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true, TLSHandshakeTimeout: 15 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// fieldmark posts metadata to Fieldmark's API. Its errors hold a status or
// a fixed word, never a body or a URL.
func fieldmark(ctx context.Context, hc *http.Client, cfg Config, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.API+path, bytes.NewReader(body))
	if err != nil {
		return errors.New("the request could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+cfg.APIKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "fieldmark-probe/"+Version)
	resp, err := hc.Do(req)
	if err != nil {
		return errors.New(failure(err) + " error reaching Fieldmark")
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// The status alone. Whatever answered may not be Fieldmark, and its
		// text could repeat a header or a path into the CI log.
		return fmt.Errorf("Fieldmark answered %d", resp.StatusCode)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return errors.New("Fieldmark's answer could not be read")
	}
	return nil
}

func failure(err error) string {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "timeout"
	}
	return "network"
}

// send makes the one request of a probe. It reports the status and, when
// there was no usable answer, why, as one of the words Fieldmark accepts.
// The answer's body is thrown away unread: it may repeat the canary.
func send(ctx context.Context, hc *http.Client, r Route, canaryURL string) (status int, problem string) {
	body, _ := json.Marshal(map[string]any{
		"model":      r.Model,
		"max_tokens": maxTokens,
		"messages":   []map[string]string{{"role": "user", "content": plantText + canaryURL + ask}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.Endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, "network"
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", anthropicVersion)
	req.Header.Set("User-Agent", "fieldmark-probe/"+Version)
	if r.Bearer {
		req.Header.Set("Authorization", "Bearer "+r.Key)
	} else {
		req.Header.Set("x-api-key", r.Key)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return 0, failure(err)
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 && resp.StatusCode <= 399 {
		return resp.StatusCode, "redirect"
	}
	return resp.StatusCode, ""
}

// run probes every route once and reports each result. It returns false if
// any probe did not complete: a probe that could not run is not a pass, and
// a green CI job must not suggest it was.
func run(ctx context.Context, cfg Config, out io.Writer) bool {
	hc := client(cfg.Timeout)
	ok := true
	var left []unprobed
	reported := false
	for _, r := range cfg.Routes {
		say := func(format string, a ...any) {
			fmt.Fprintf(out, "%s (%s, model %s): %s\n", r.BaseURL, r.Provider, r.Model, fmt.Sprintf(format, a...))
		}
		var c minted
		err := fieldmark(ctx, hc, cfg, "/v1/canaries", map[string]any{"kind": "probe", "probe": map[string]string{
			"provider": r.Provider, "base_url": r.BaseURL, "model": r.Model,
			"repo": cfg.Repo, "run": cfg.Run, "probe_version": Version,
		}}, &c)
		if err == nil && (c.ID == "" || c.URL == "") {
			err = errors.New("Fieldmark's answer held no canary")
		}
		if err != nil {
			say("not probed: no canary (%v)", err)
			ok = false
			continue
		}
		// From here the canary exists. Its value is never printed (rule 6);
		// Fieldmark's page shows its prefix beside this run.
		status, problem := send(ctx, hc, r, c.URL)
		res := map[string]any{"canary_id": c.ID, "state": "sent", "http_status": status, "error": problem}
		switch {
		case problem == "redirect":
			res["state"] = "test_error"
			say("test error: the route answered %d, a redirect, which the probe does not follow. List the address it redirects to", status)
		case problem != "":
			res["state"] = "test_error"
			say("test error: no answer (%s). This says nothing about the route", problem)
		case status < 200 || status > 299:
			res["state"] = "test_error"
			say("test error: the route answered %d. This says nothing about the route; check the key (%s) and the model name", status, r.KeyEnv)
		default:
			say("canary sent, the route answered %d. No result yet: Fieldmark alerts if the canary is ever used", status)
		}
		if res["state"] != "sent" {
			ok = false
		}
		var ans struct {
			Unprobed []unprobed `json:"unprobed_routes"`
		}
		if err := fieldmark(ctx, hc, cfg, "/v1/probes", res, &ans); err != nil {
			say("the result did not reach Fieldmark (%v); the page will show this probe as not reported", err)
			ok = false
			continue
		}
		left, reported = ans.Unprobed, true
	}
	// Each answer was made before the later routes had a canary, and a later
	// route's report may have failed: a listed route is never "not in this
	// run". What went wrong with it is on its own line above.
	listed := map[string]bool{}
	for _, r := range cfg.Routes {
		listed[r.BaseURL] = true
	}
	left = slices.DeleteFunc(left, func(u unprobed) bool { return listed[u.BaseURL] })
	if reported && len(left) > 0 {
		fmt.Fprintf(out, "\nNot probed: %d route(s) your agent sessions used in the last 90 days are not in this run:\n", len(left))
		// The names come from the service. A CI log is not a place to trust
		// them: only a plain scheme://host[:port] is printed, so a name that
		// kept a credential, path or query is counted and not shown.
		hidden := 0
		for _, u := range left {
			scheme, host, found := strings.Cut(u.BaseURL, "://")
			if !found || !schemeRE.MatchString(scheme) || !hostRE.MatchString(host) || !providerRE.MatchString(u.Provider) {
				hidden++
				continue
			}
			fmt.Fprintf(out, "  %s (%s)\n", u.BaseURL, u.Provider)
		}
		if hidden > 0 {
			fmt.Fprintf(out, "  %d more, whose name is not a plain address; see the Fieldmark page\n", hidden)
		}
		fmt.Fprintln(out, "Add the ones that speak the Anthropic Messages API to `routes`. Others (Bedrock, Vertex, Foundry) cannot be probed yet.")
	}
	return ok
}
