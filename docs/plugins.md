# Connection plugins

The agent itself accepts clients over WebSocket. A connection plugin adds
another way in: plain TCP, a chat app, a message queue. It is a separate
program, in any language, that the agent starts and keeps running.

A plugin is a client of the agent like any other. It connects to the agent's
WebSocket, uses the [same protocol](protocol.md), and has no other access.
It can work in two ways:

- **Pass messages on.** Its clients log in to the agent themselves, with
  `auth.login`. `examples/plugins/tcp` does this, in Python.
- **Act for its clients**, such as a chat bot. The plugin holds the client
  token and logs in itself. It must then decide who may use it, because
  anyone it lets in controls the agent.

(To give the *model* new tools, write a tool package instead; see the README.)

## Writing one

A plugin is a folder in `plugins.dir` with a `plugin.yaml`:

```yaml
name: tcp                 # the same as the folder's name
kind: connection
run:
  command: ./bin/${os}-${arch}/tcp    # or python3, with args: ["${dir}/tcp.py"]
env:     {}               # optional: fixed variables
secrets: []               # optional: variables copied from the agent's environment
setup:   setup.sh         # optional: run only by `agent plugin setup NAME`, which asks first
```

It runs only if `agent.yaml` names it:

```yaml
plugins:
  dir: plugins
  enabled:
    - name: tcp
      settings: {port: 7701}
```

The agent starts it with:

- `AGENT_URL`: the agent's WebSocket address
- `PLUGIN_SETTINGS`: its `settings` from `agent.yaml`, as JSON (`{}` if none)
- `PATH`, `HOME`, `LANG`, `TMPDIR`, `USER`, and what `env` and `secrets` name.
  A plugin that logs in itself lists `AGENT_TOKEN` under `secrets`, and the
  agent must then be started with `$AGENT_TOKEN` set.

A plugin must:

- **exit when its stdin closes**: that is how the agent stops it. After 3
  seconds it is killed.
- retry or fail on its own if it cannot connect. If it exits, the agent
  starts it again, after a pause that grows from 1 to 30 seconds.

What it prints goes to the agent's log.
