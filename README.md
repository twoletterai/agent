# agent

An edge AI agent with personas, memory, etc.

A single Go binary that runs on a machine, or in a container. It can run
commands there, within limits you set, has its own memory, and gets more
tools from tool packages.
Clients connect over WebSocket, with JSON-RPC, and can keep talking to the
agent while it works. Each agent has a name, so you can run several, on one
computer or many.

## Layout

```
src/                  the agent (one Go module)
  cmd/agent           the server
  cmd/agentctl        a terminal client
  internal/           sessions, built-in tools, tool package loader, server
  pkg/protocol        the messages between clients and the agent
  pkg/mcp             minimal MCP client and server, for Go tool packages
examples/tools/       example tool packages
  hostinfo/           a working Go tool package (its own Go module)
  s3/                 a template that wraps an existing S3 MCP server
examples/plugins/     example connection plugins
  tcp/                plain TCP, in Python
docs/protocol.md      how to write a client
docs/rules.md         how to limit what the agent may do
docs/plugins.md       how to write a connection plugin
agent.example.yaml    example config
docker/               Dockerfile and the config used in the image
docker-compose.yaml   how to run it with Docker Compose
```

## Install

Take the program for your system from the
[latest release](https://github.com/twoletterai/agent/releases/latest), or
from the [development build](https://github.com/twoletterai/agent/releases/tag/dev-latest)
of the `dev` branch.

| System | File |
|---|---|
| Mac with Apple silicon | `agent-darwin-arm64` |
| Mac with Intel | `agent-darwin-amd64` |
| Linux | `agent-linux-amd64`, `agent-linux-arm64` |
| Windows | `agent-windows-amd64.exe`, `agent-windows-arm64.exe` |

On a Mac or Linux, make it executable and put it on your `PATH`:

```bash
curl -fLo agent https://github.com/twoletterai/agent/releases/latest/download/agent-linux-amd64
chmod +x agent
sudo mv agent /usr/local/bin/
```

The programs are not signed. If a Mac refuses to open one that a browser
downloaded, run `xattr -d com.apple.quarantine agent`. On Windows, the agent
needs `bash` or `sh` on the `PATH` to run commands, such as Git's.

It starts without a config file. To choose models or set limits, write
`~/.config/agent/agent.yaml`, starting from
[agent.example.yaml](agent.example.yaml).

## Quick start, from source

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

**The agent can run any command you can**, unless you limit it: see
[docs/rules.md](docs/rules.md).

Clients log in with a token. Set your own in `AGENT_TOKEN`, or let the agent
make one: it is kept in `~/.config/agent/tokens/<agent's name>`, readable only
by you, and `agentctl` finds it there.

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
export ANTHROPIC_API_KEY=...                 # Claude API key
docker compose up --build -d
docker compose exec agent agentctl
```

`docker/Dockerfile` builds the agent, `agentctl` and the example tool
packages into a small Debian image that runs as a non-root user. The
port is published on `127.0.0.1` only. The agent's memory, sessions, shared
files and client token live in the `agent-data` volume at `/data`. To
connect from outside the container, set your own token in `AGENT_TOKEN`, for
both the agent and the client. The config is `docker/agent.yaml`; `docker-compose.yaml` shows how to mount
your own config, tool packages or shared files.

To build the image on its own:

```bash
docker build -f docker/Dockerfile -t twoletterai/agent .
```

## Configuration

Settings come from `agent.yaml` (see `agent.example.yaml`): the one in the
current folder, or else `~/.config/agent/agent.yaml`, or the one named with
`-config`. Relative paths in it start from its own folder. These
environment variables override the file when set:

| Variable | Setting |
|---|---|
| `AGENT_NAME` | `name` |
| `AGENT_COMPUTER` | `computer` |
| `AGENT_LISTEN` | `listen` |
| `AGENT_TOKEN_FILE` | `token_file` |
| `AGENT_RULES_FILE` | `rules_file` |
| `AGENT_PLUGINS_DIR` | `plugins.dir` |
| `AGENT_MODEL` | `default_model` (a model's name) |
| `AGENT_MAX_STEPS` | `max_steps` |
| `AGENT_MAX_EVENTS` | `max_events` |
| `AGENT_SYSTEM_PROMPT` | `system_prompt` |
| `AGENT_MEMORY_DIR` | `memory_dir` |
| `AGENT_SESSIONS_DIR` | `sessions_dir`; set but empty keeps sessions in memory only |
| `AGENT_TOOLS_DIR` | `tools.dir` |
| `AGENT_TOOLS_ENABLED` | `tools.enabled`, comma-separated; set but empty enables none |

Paths given this way are relative to the working directory. The file
and command lists and the model list can only be set in the file, so what the
agent can reach stays in one reviewed place.

Secrets never go in `agent.yaml`. The client token is `AGENT_TOKEN` or, if
that is not set, the content of `token_file`. The Claude API key comes from
`ANTHROPIC_API_KEY`, and each package's declared `secrets` from the
environment.

### Names, and several agents on one computer

`name` is what people call the agent and `computer` what they call the
machine (by default its host name). The agent knows both, and tells clients
when they log in, along with a permanent `id` that survives renaming.

To run several agents on one computer, give each its own folder with its own
`agent.yaml`, `name` and `listen` port, such as
`~/.config/agent/bob/agent.yaml`. Ids, memory and sessions are kept in `data/`
beside each `agent.yaml`, and tokens by name, so they stay apart. Then:

```bash
./bin/agent -config ~/.config/agent/bob/agent.yaml
./bin/agentctl -agent Bob -addr ws://127.0.0.1:7701
```

Renaming an agent gives it a new token, unless you set `token_file`.

## How it fits together

```
client ──JSON-RPC over WebSocket──▶ server ──▶ session ──▶ model (Claude API, or a local / OpenAI-compatible server)
             ▲                                       │
connection plugin (optional)                         ├── built-in tools: commands, files, memory
                                                     └── tool packages ──stdio MCP──▶ tool processes
```

- **Session** (`src/internal/session`): one conversation. It keeps a numbered
  event log, so a client that drops can reconnect with `since` and
  miss nothing. Between every model call and tool call it checks for new
  messages; that checkpoint is what lets the agent change course mid-task.
- **Saved sessions** (`src/internal/session/store.go`): each session is a
  folder under `sessions_dir` (default `data/sessions`):

  ```
  data/sessions/<id>/
    meta.json       id, model, creation time
    history.jsonl   the conversation sent to the model, one change per line
    events.jsonl    the event log clients replay
  ```

  Lines are appended as they happen, so a crash loses at most the line being
  written; a cut-off last line is dropped on the next start. On startup the
  agent loads every saved session. If it stopped in the middle of tool
  calls, those calls get an error result ("the agent restarted") and the
  turn ends with reason `restarted`, so the history stays valid. Messages
  that were queued but not yet started are not saved. Files are created
  with mode 0600 in a 0700 folder. `sessions_dir: ""` keeps sessions in
  memory only.
- **Searching old conversations** (`src/internal/session/search.go`): the agent
  has a `history_search` tool that finds a phrase in every saved session, and
  clients have the `history.search` method. So what was said in one session
  can come up in another; delete a session to remove it from both.
- **Event log size** (`max_events`, default 10000): each session keeps at
  least that many events and at most twice that. When it reaches twice,
  it compacts: in finished turns, each run of `text_delta` events becomes
  one event with the whole text (keeping the seq of the last piece), then
  only the newest `max_events` are kept and `events.jsonl` is rewritten to
  match. Seqs then have gaps. A client resuming from a seq older than what
  is kept gets what is left; it can tell because the first event's seq is
  more than `since + 1`. The conversation sent to the model
  (`history.jsonl`) is never trimmed by this.
- **Commands** (`src/internal/command`): `run_command` runs a shell command as
  the agent's own user, after checking it against your lists. It does not get
  the client token, API keys or tool packages' secrets in its environment.
- **File and memory tools** (`src/internal/tools`): `list_files`, `read_file`,
  `edit_file` and `write_file`
  only reach paths under `files:` in the config, checked after following
  symlinks, with write access per root. `memory_*` tools manage the agent's
  own notes; `MEMORY.md` is loaded into every new session.
- **Models** (`src/internal/llm`): see below.
- **Tool packages** (`src/internal/toolpkg`): see below.

## Clients and plugins

Clients speak JSON-RPC 2.0 over WebSocket. [docs/protocol.md](docs/protocol.md)
describes every message. There is no other way in, unless you enable a
connection plugin: a separate program, in any language, that clients connect
to instead and that passes their messages on.
[docs/plugins.md](docs/plugins.md) explains how to write one.

```bash
./bin/agent plugin list
./bin/agent plugin setup tcp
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

- Every client must log in with the client token, on every connection,
  including through a plugin. The token is random and made on first start.
- Listens on `127.0.0.1` only. Traffic is not encrypted, so to connect from
  another computer use a VPN, an SSH tunnel or a TLS proxy.
- Browser connections from other websites are rejected.
- Commands are not limited by default. Block and allow lists, enforced outside
  the model, and a rules file limit them: see [docs/rules.md](docs/rules.md).
- The file tools reach only the folders you list, checked after following
  symlinks. Commands are not bound by that list.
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
| `max_tokens` | Cap per response (default 64000 for `anthropic`; for `openai` 8192, or a quarter of `context_tokens` if that is less) |
| `context_tokens` | How much the model can take in at once (default 200000 for `anthropic`, 32768 for `openai`). See [Long conversations](#long-conversations) |
| `description` | What the model is good for, in your words. Shown to a model that may hand it tasks |
| `effort` | `anthropic` only: `low`, `medium`, `high`, `xhigh` or `max` |
| `refusal_fallback` | `anthropic` only, default `true`: if the model declines on policy grounds, the API retries on a fallback model in the same call (a beta) |

### Local models, and handing over heavy tasks

An agent can run entirely on a local model: list only that one, and nothing
is sent to a provider. Use a model that supports tool calls.

It can also work on a local model and hand heavier tasks to another one:

```yaml
models:
  - name: local
    provider: openai
    model: qwen3
    base_url: http://127.0.0.1:8080/v1
    context_tokens: 32768
  - name: opus
    provider: anthropic
    model: claude-opus-5-5
    description: Slower and costs money. For hard bugs and large changes.
default_model: local
delegate_to: [opus]
```

The local model then has a `delegate_task` tool and decides when to use it.
The other model gets the task as the local model describes it, not the
conversation, and works on it with the same tools, command lists and
`RULES.md`. Its answer goes back to the local model.

The task, and everything the other model reads while working on it, is sent to
that model's provider. Without `delegate_to`, nothing is handed over.

### Long conversations

When a conversation nears `context_tokens`, the model in use summarises the
older part and carries on from the summary. The newest messages stay word for
word. Clients still see the full event log, and get a `compacted` event. Very
long tool output is shortened in the middle before the model sees it.

Set `context_tokens` to what your local server was started with
(`llama-server -c`, or Ollama's `num_ctx`, which can be small by default). If
it is set too high, some servers silently drop the start of the conversation
instead of reporting an error. Current Claude models take up to 1000000; the
lower default keeps the cost of each request down.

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
  `session.delete`.
- A single message too large for the model's context is refused, not split.
- No built-in encryption (TLS), and one token gives full access: there are no
  separate users or roles.
- No way to find agents on other computers.
- No checksums or signatures on tool packages, and no per-package network limits.
- The `hostinfo` example's `disk_free` tool builds on Linux and macOS only.

## Reading the code

Start with these, in order:

1. `src/cmd/agent/serve.go`: how the agent starts and what it wires
   together.
2. `src/internal/session/session.go`: the package comment explains how a
   session works and lists its files. `turn.go` is the core loop: call the
   model, run tools, hand over new messages.
3. `src/internal/server/server.go` and `conn.go`: how a client connects.
4. `src/internal/llm/llm.go`, then one provider file, such as `openai.go`.

## Development

```bash
make test                # go test -race ./... in src/
scripts/build.sh test    # all systems, into dist/
```

To publish a release, push a tag; the rest is automatic:

```bash
git tag v1.2.0
git push origin v1.2.0
```

The `v` is optional. A tag with a `-`, such as `v1.2.0-rc1`, becomes a
prerelease. Every push to `dev` replaces the development build.
