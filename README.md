# agent

An edge AI agent with personas, memory, etc.

A single Go binary that runs on a machine. It has its own memory directory,
access only to the files you allow, and tools that come from tool packages.
Clients connect over WebSocket and can keep talking to the agent while it
works.

## Layout

```
src/                  the agent (one Go module)
  cmd/agent           the server
  cmd/agentctl        a terminal client
  internal/           sessions, built-in tools, tool package loader, server
  pkg/mcp             minimal MCP client and server, for Go tool packages
examples/tools/       example tool packages
  hostinfo/           a working Go tool package (its own Go module)
  s3/                 a template that wraps an existing S3 MCP server
agent.example.yaml    example config
docker/               Dockerfile and the config used in the image
docker-compose.yaml   how to run it with Docker Compose
```

## Quick start

```bash
make all                      # builds bin/agent, bin/agentctl and the example tools
cp agent.example.yaml agent.yaml
mkdir -p data/shared
ant auth login                # or: export ANTHROPIC_API_KEY=...
./bin/agent                   # listens on 127.0.0.1:7700
```

In another terminal:

```bash
./bin/agentctl -session main
```

Type a message and press Enter. While the agent is working you can keep
typing:

| You type      | What happens |
|---------------|--------------|
| `text`        | **steer**: handed to the agent at its next checkpoint (after the current model call or tool calls), without stopping its work |
| `/i text`     | **interrupt**: stop now, then handle this instead |
| `/q text`     | **queue**: handle after the current task, as its own turn |
| `/stop`       | interrupt with no new message |

## Docker

```bash
export AGENT_TOKEN=$(openssl rand -hex 32)   # clients send this token
export ANTHROPIC_API_KEY=...                 # Claude API key
docker compose up --build -d
AGENT_TOKEN=$AGENT_TOKEN ./bin/agentctl      # or: docker compose exec agent agentctl
```

`docker/Dockerfile` builds the agent, `agentctl` and the example tool
packages into a small Debian image that runs as a non-root user. Inside the
container the agent listens on all interfaces, so it refuses to start
without `AGENT_TOKEN`; Compose publishes the port on `127.0.0.1` only. The
agent's memory and shared files live in the `agent-data` volume at `/data`.
The config is `docker/agent.yaml`; `docker-compose.yaml` shows how to mount
your own config, tool packages or shared files.

To build the image on its own:

```bash
docker build -f docker/Dockerfile -t twoletterai/agent .
```

## Configuration

Settings come from `agent.yaml` (see `agent.example.yaml`). These
environment variables override the file when set:

| Variable | Setting |
|---|---|
| `AGENT_LISTEN` | `listen` |
| `AGENT_MODEL` | `default_model` (a model's name) |
| `AGENT_MAX_STEPS` | `max_steps` |
| `AGENT_MAX_EVENTS` | `max_events` |
| `AGENT_SYSTEM_PROMPT` | `system_prompt` |
| `AGENT_MEMORY_DIR` | `memory_dir` |
| `AGENT_SESSIONS_DIR` | `sessions_dir`; set but empty keeps sessions in memory only |
| `AGENT_TOOLS_DIR` | `tools.dir` |
| `AGENT_TOOLS_ENABLED` | `tools.enabled`, comma-separated; set but empty enables none |

Paths given this way are relative to the working directory. The file
allowlist (`files:`) and the model list (`models:`) can only be set in the
file, so what the agent can reach stays in one reviewed place.

Secrets are only ever read from the environment: the client token from
`AGENT_TOKEN` (the name is set by `token_env`), the Claude API key from
`ANTHROPIC_API_KEY`, and each tool package's declared `secrets`.

## How it fits together

```
client ──WebSocket──▶ server ──▶ session ──▶ model (Claude API, or a local / OpenAI-compatible server)
                                    │
                                    ├── built-in tools: files (allowlist), memory
                                    └── tool packages ──stdio MCP──▶ tool processes
```

- **Session** (`src/internal/session`): one conversation. It keeps a numbered
  event log, so a client that drops can reconnect with `?since=<seq>` and
  miss nothing. Between every model call and tool call it checks for new
  messages; that checkpoint is what lets the agent change course mid-task.
- **Saved sessions** (`src/internal/session/store.go`): each session is a
  folder under `sessions_dir` (default `data/sessions`):

  ```
  data/sessions/<id>/
    meta.json       id, model, creation time
    history.jsonl   the conversation sent to the model, one change per line
    events.jsonl    the event log clients replay with ?since=N
  ```

  Lines are appended as they happen, so a crash loses at most the line being
  written; a cut-off last line is dropped on the next start. On startup the
  agent loads every saved session. If it stopped in the middle of tool
  calls, those calls get an error result ("the agent restarted") and the
  turn ends with reason `restarted`, so the history stays valid. Messages
  that were queued but not yet started are not saved. Files are created
  with mode 0600 in a 0700 folder. `sessions_dir: ""` keeps sessions in
  memory only.
- **Event log size** (`max_events`, default 10000): each session keeps at
  least that many events and at most twice that. When it reaches twice,
  it compacts: in finished turns, each run of `text_delta` events becomes
  one event with the whole text (keeping the seq of the last piece), then
  only the newest `max_events` are kept and `events.jsonl` is rewritten to
  match. Seqs then have gaps. A client resuming from a seq older than what
  is kept gets what is left; it can tell because the first event's seq is
  more than `since + 1`. The conversation sent to the model
  (`history.jsonl`) is never trimmed by this.
- **Built-in tools** (`src/internal/tools`): `list_files`, `read_file` and `write_file`
  only reach paths under `files:` in the config, checked after following
  symlinks, with write access per root. `memory_*` tools manage the agent's
  own notes; `MEMORY.md` is loaded into every new session.
- **Models** (`src/internal/llm`): see below.
- **Tool packages** (`src/internal/toolpkg`): see below.

## Protocol

`GET /v1/sessions/{id}/ws?since=N` opens a WebSocket (the session is created
if new). Send JSON inputs; receive JSON events.

```jsonc
// client → agent
{"type":"message", "id":"c1", "text":"...", "mode":"steer"}   // or "interrupt", "queue"
{"type":"message", "id":"c2", "text":"...", "model":"local"}  // switch model (optional)
{"type":"interrupt", "id":"c3"}

// agent → client (every event has seq and time)
{"seq":1, "type":"ack", "id":"c1", "reason":"starting"}   // or at_checkpoint, interrupting, queued
{"seq":2, "type":"turn_start", "model":"opus"}
{"seq":3, "type":"text_delta", "text":"Let me look"}
{"seq":4, "type":"tool_call", "name":"read_file", "tool_use_id":"toolu_...", "input":{...}}
{"seq":5, "type":"tool_result", "name":"read_file", "tool_use_id":"toolu_...", "text":"...", "is_error":false}
{"seq":6, "type":"steered", "text":"1 message(s)"}
{"seq":7, "type":"turn_end", "reason":"done"}             // or interrupted, error, refusal, max_steps
{"seq":8, "type":"model", "model":"local"}                // the session switched model
```

`?model=NAME` on the WebSocket URL picks the model of a new session.

Plain HTTP works too, for clients that only need to send a command or check
the latest output:

```
GET  /v1/sessions                     list sessions -> [{"id", "model"}]
POST /v1/sessions                     create a session; body {"model": ...} optional -> {"id", "model"}
DELETE /v1/sessions/{id}              stop a session and delete its saved files
POST /v1/sessions/{id}/input          send one input -> its ack event
GET  /v1/sessions/{id}/events?since=N events after seq N
GET  /v1/tools                        the tools the model can call
GET  /v1/models                       the models clients may choose from, and the default
GET  /healthz
```

## Tool packages

Every tool beyond the built-in ones comes from a tool package: a directory
with a `tool.yaml`. A package runs only if `tools.enabled` in `agent.yaml`
names it, and the agent looks for packages in `tools.dir`.

```yaml
name: s3
kind: mcp                 # or "instructions": Markdown only, no process
run:
  command: ./bin/${os}-${arch}/s3-mcp    # or e.g. uvx <package>
env:     {AWS_REGION: us-east-1}
secrets: [AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY]
setup:   setup.sh
```

- **mcp** packages are separate processes that speak the
  [Model Context Protocol](https://modelcontextprotocol.io) on stdin and
  stdout, so they can be written in any language, and existing MCP servers
  work as tool packages. One package can offer several tools; they appear
  to the model as `<package>__<tool>`. A process that crashes is restarted
  on its next call; an interrupt sends it an MCP cancellation.
- **INSTRUCTIONS.md** in a package is added to the system prompt, to teach
  the model when and how to use its tools.
- **secrets** are copied from the agent's environment into that package's
  process only. It gets no other environment beyond `PATH`, `HOME`, `LANG`,
  `TMPDIR` and `USER`. The model never sees secret values.
- **setup** scripts never run automatically. `agent tool setup NAME` prints
  the script and asks before running it.

`examples/tools/hostinfo` is a working example in Go. It has its own
`go.mod` and uses the small MCP helper in `src/pkg/mcp`, the same way a
tool package in a separate repository would. `examples/tools/s3` is a
template for wrapping an existing S3 MCP server.

```bash
./bin/agent tool list
./bin/agent tool setup s3
```

## Security defaults

- Listens on `127.0.0.1` only. To listen on another address you must set a
  client token in `$AGENT_TOKEN`; clients send it as
  `Authorization: Bearer <token>` (or `?token=` from a browser).
- Cross-origin browser WebSocket connections are rejected.
- File access is limited to the allowlist, checked after following symlinks.
- Tool inputs are checked against the tool's schema before a tool runs.

## Models

`models:` in `agent.yaml` lists the models this agent may use. Clients pick
one by name when they create a session, or in any message; `default_model`
is used otherwise.

```yaml
models:
  - name: opus
    provider: anthropic          # Claude
    model: claude-opus-5-5
    effort: high
  - name: local
    provider: openai             # anything speaking OpenAI Chat Completions
    model: qwen3
    base_url: http://127.0.0.1:8080/v1
default_model: opus
```

| Field | Meaning |
|---|---|
| `name` | What clients use to pick the model |
| `provider` | `anthropic` or `openai` |
| `model` | The provider's id for the model |
| `base_url` | API address; required for `openai`, optional for `anthropic` |
| `api_key_env` | Environment variable holding the API key. `anthropic` defaults to `ANTHROPIC_API_KEY` or an `ant auth login` profile; local servers usually need none |
| `max_tokens` | Cap per response (default 64000 for `anthropic`, 8192 for `openai`) |
| `effort` | `anthropic` only: `low`, `medium`, `high`, `xhigh` or `max` |
| `refusal_fallback` | `anthropic` only, default `true`: if the model declines on policy grounds, the API retries on a fallback model in the same call (a beta) |

A model named in a message is used from the moment the agent reads that
message: a steer message switches at the next checkpoint, an interrupt or
queued message at the start of its turn. The choice sticks until another
message names a different model. Conversations are kept in a
provider-neutral form, so one session can move between Claude and a local
model; Claude's thinking blocks are kept and sent back to Claude unchanged.

Each provider is one file in `src/internal/llm`: `anthropic.go` uses the
Anthropic Go SDK; `openai.go` is plain HTTP and server-sent events, and
works with llama.cpp's `llama-server` (start it with `--jinja` for tool
calls), Ollama (`http://127.0.0.1:11434/v1`), vLLM and LM Studio. Local
models are less reliable than Claude at multi-step tool use; pick one
trained for tool calling.

## Not done yet

- `history.jsonl` grows with the conversation; delete old sessions with
  `DELETE /v1/sessions/{id}`.
- No context compaction yet, so a very long session will eventually hit the
  context window.
- No checksums or signatures on tool packages, and no per-package network limits.
- No approval step for dangerous tool calls (for example, overwriting a
  file).
- The `hostinfo` example's `disk_free` tool builds on Linux and macOS only.

## Reading the code

Start with these, in order:

1. `src/cmd/agent/serve.go`: how the agent starts and what it wires
   together.
2. `src/internal/session/session.go`: the package comment explains how a
   session works and lists its files. `turn.go` is the core loop: call the
   model, run tools, hand over new messages.
3. `src/internal/server/websocket.go`: how a client connects.
4. `src/internal/llm/llm.go`, then one provider file, such as `openai.go`.

## Development

```bash
make test        # go test -race ./... in src/
```
