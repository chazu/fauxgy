# fauxgy

fauxgy is a stand-in for the Antigravity CLI (`agy`). It accepts the command
line that [axo](https://github.com/rakyll/axo) passes to `agy -p` and prints
the same stream of JSON events, but it sends the work to the
[DeepSeek API](https://api-docs.deepseek.com/).

axo is a task orchestrator for [AX](https://github.com/google/ax). It runs
`agy` four ways: to plan, to work inside a sandbox, to review, and to write
the answer. With fauxgy as its `agy`, axo needs no Antigravity install and no
Google sign-in.

Only DeepSeek is supported.

## Install

```bash
make install   # go install, to $(go env GOPATH)/bin
```

fauxgy needs Go 1.26 or later and has no dependencies.

## Use with axo

```bash
export DEEPSEEK_API_KEY=sk-...
axo --agy-bin "$(command -v fauxgy)" --model deepseek-flash "your goal"
```

`AGY_BIN=fauxgy` does the same as `--agy-bin`.

axo passes a Gemini model name unless you set `--model`. fauxgy then uses
`$FAUXGY_MODEL`, or `deepseek-v4-pro`.

### A remote AX cluster

This is the full command for an AX cluster that is reached through a
port-forward. It was tested against a k3s cluster about 170 ms away.

```bash
export KUBECONFIG=~/.kube/kiruko.yaml
kubectl -n ax-system port-forward svc/ax-server 18080:8080 &

export AX_TASK_IMAGE="ghcr.io/google/ax/ax-runner@sha256:0937ebe5ad2d8db6bb25e88ded44d2d65de1b1bd8f0a9a97c6bb3787407d9947"
doppler run -p ax -c prd --only-secrets DEEPSEEK_API_KEY -- \
  axo --agy-bin "$(command -v fauxgy)" --ax-bin ~/.ax/bin/ax \
      --server http://127.0.0.1:18080 --context kiruko \
      --model deepseek-flash \
      --workspace '{"setup":{"git":[{"repo":"https://github.com/chalk/chalk"}]}}' \
      "How many JavaScript source files does this library have?"
```

- `--server` is for axo's own calls to ax-server. It also skips the ax CLI's
  tunnel health check, which fails over a slow link.
- `--context` is for `ax ssh`, which the workers run. It needs the kube
  context of the AX cluster to reach the router. Without it, `ax ssh` uses
  your current context.
- `AX_TASK_IMAGE` must be an image that the cluster can pull. axo's default
  is a local registry.
- The key is read on this machine, outside the sandboxes. The tasks never
  hold it.

## Use alone

```bash
fauxgy -p "Explain what a mutex is in two sentences."
fauxgy --output-format stream-json --json-schema '{"type":"object","required":["answer"]}' \
       -p 'Reply as json: {"answer": "<text>"}'
```

## Flags

| Flag | What it does |
|---|---|
| `-p PROMPT` | The prompt. fauxgy runs it and exits. |
| `--output-format` | `text` (default) prints the final response. `stream-json` prints agy's events. |
| `--model` | `deepseek-v4-pro` or `deepseek-flash`. Another name selects `$FAUXGY_MODEL`. |
| `--effort` | Reasoning effort: `none`, `low`, `medium`, `high`, `xhigh` or `max`. |
| `--json-schema` | A JSON schema for the final response. |
| `--settings` | Session settings as JSON. A rule `command(<program>)` in `permissions.allow` lets the model run that program. |
| `--dangerously-skip-permissions` | Lets the model run every program. |
| `--disable-slash-commands`, `--mode`, `--project` | Accepted for agy. No effect. |
| `--version` | Prints the version. |

## Environment

| Variable | What it does |
|---|---|
| `DEEPSEEK_API_KEY` | DeepSeek API key. Required. |
| `DEEPSEEK_BASE_URL` | API base URL. Default: `https://api.deepseek.com`. |
| `FAUXGY_MODEL` | Model for a `--model` that is not a DeepSeek model. Default: `deepseek-v4-pro`. |
| `FAUXGY_MAX_TURNS` | Model replies that may run commands. Default: 80. |
| `FAUXGY_COMMAND_TIMEOUT` | Time limit for one command. Default: `10m`. |
| `FAUXGY_LOG` | Appends debug records to this file: each reply, each command, and token counts. It never holds the key. |

## How it runs commands

The model has one tool, `run_command`, as in agy. fauxgy is stricter than a
shell:

- No shell runs the command line. fauxgy splits it into arguments and starts
  the program directly.
- The first word must equal an allowed program exactly. axo allows only its
  `ax` binary, so a worker can run `ax ... ssh <task> -- sh -lc '...'` and
  nothing else on your machine.
- A shell operator or expansion outside single quotes is refused: `;`, `&`,
  `|`, `<`, `>`, `$`, backticks and parentheses. Inside the single-quoted
  remote command they are text, and the shell in the sandbox runs them.
- A refused command is not run. The model gets the reason and can try again.

The model can still run every `ax` subcommand, such as `ax delete task`. That
is the same grant that axo gives the real agy.

## The agy protocol

fauxgy writes one JSON object for each line:

```json
{"event":"init","init":{"model":"deepseek-flash"}}
{"event":"step_update","step_update":{"step_index":1,"state":"DONE","step_type":"agent_response","text_delta":"..."}}
{"event":"step_update","step_update":{"step_index":2,"state":"ACTIVE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"..."}}}}
{"event":"step_update","step_update":{"step_index":2,"state":"DONE","step_type":"tool","tool_name":"run_command","tool_info":{"name":"run_command","parameters":{"CommandLine":"..."},"output":"Command exited with code 0.\nCommand output:\n..."}}}
{"event":"result","result":{"status":"SUCCESS","response":"...","structured_output":{}}}
```

A failed call ends with `"status":"ERROR"` and an `error` text. The shapes
come from axo's parser (`agy.go`), not from agy's own documentation, so they
cover what axo reads and no more.

## DeepSeek details

- Thinking mode stays on, which is the API default. With tools, the API
  rejects a request that drops the `reasoning_content` of an earlier reply,
  so fauxgy sends each assistant message back unchanged.
- A schema call without tools uses JSON mode. fauxgy checks the reply against
  the schema and asks again, up to three times, when it does not fit.
- The schema check covers `type`, `properties`, `required`, `items`, `enum`
  and `additionalProperties: false`.
- fauxgy retries a network error and HTTP 408, 429, 500, 502, 503 and 504,
  up to five times.
- Replies are not streamed. Text appears when a reply is complete.

## Limits

- One tool only. agy's file tools (`view_file`, `write_to_file`) do not
  exist, and MCP rules in `--settings` are ignored.
- No sessions, no slash commands, no images.
- Tested with axo at commit `64872de` and ax v0.4.0-rc.2.

## Develop

```bash
make test    # go vet and go test -race
make build   # bin/fauxgy
```
