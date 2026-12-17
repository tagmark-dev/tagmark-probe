# Tagmark route probe

A GitHub Action that sends one canary through each model route your agents use, from your own CI, with your own key. If anyone ever uses that canary, the route leaked it, and Tagmark sends a leak card naming the route.

A session canary tells you a session's context escaped. A probe tells you which route does it, without waiting for a real session to be the one that leaks.

## What it does

For each route you list, once per run:

1. Asks Tagmark for a probe canary, saying which route, model, repo and CI run it is for.
2. Sends one Messages API request to the route. The prompt is the canary and "Reply with the single word: ok". No tools, 16 output tokens at most.
3. Tells Tagmark whether the route answered.

Then it lists the routes your agent sessions used in the last 90 days that the run did not probe.

## What goes where

| | The route | Tagmark |
| --- | --- | --- |
| Your model key | Yes, to the address you listed. Redirects are not followed | Never |
| The canary | Yes | It minted it |
| The route's address | | Scheme, host and port. Never the path |
| Model name, repo, CI run number, probe version | Model only | Yes |
| HTTP status, or one of `timeout`, `network`, `redirect` | | Yes |
| The route's answer | | Never. It is thrown away unread |

Addresses must be `https`. The log shows no key, no path and no canary.

## Reading the result

- **canary sent** is not a pass. It means the route has the canary and nobody has used it yet. The canary stays live: a route that logs prompts today and loses them next month is still caught. The Tagmark page reads "none observed".
- **test error** means the probe could not run (a refused key, a wrong model name, a timeout). It says nothing about the route, and the job fails so that a green run never hides it.
- **not probed** routes are named at the end of the run and on the Tagmark page.

## Cost

One short request per route per run. `max-requests` (default 10) is a hard cap: a run that lists more routes than that sends nothing and fails. Nothing is retried.

## Setup

See [example-workflow.yml](example-workflow.yml). Pin `tagmark-dev/tagmark-probe` to a full commit SHA you have reviewed, point `api-url` at `https://app.tagmark.dev` (for the Tagmark hosted beta), and list each route as:

```
<base URL> <model> <name of the env variable holding the key> [bearer]
```

The base URL is what you would set `ANTHROPIC_BASE_URL` to. Add `bearer` for a gateway that takes the key as `Authorization: Bearer`; the default is `x-api-key`. Put the keys in the job's `env` from secrets. `TAGMARK_API_KEY` is a Tagmark client key (`tmk_…`).

You can verify all guarantees locally with zero external dependencies:

```sh
go test -race -count=1 ./...
```

## Limits

- Only routes that speak the Anthropic Messages API. Bedrock, Vertex and Foundry routes show as "not probed".
- Only API keys. Never a Claude subscription login.
- The runner needs Go 1.25 or later (GitHub-hosted runners have it). The probe uses the standard library only.
- One probe per host: Tagmark knows a route by scheme, host and port.
- If your own gateway or security proxy looks up links it finds in prompts, it will use the canary and every run will send a leak card. Check before you schedule the probe; Tagmark cannot yet mark a known scanner as expected.
- A leak is only seen if someone uses the canary. A route that stores prompts and never touches them stays invisible.
