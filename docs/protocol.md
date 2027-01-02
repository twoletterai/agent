# Agent protocol, version 1

How clients talk to an agent: [JSON-RPC 2.0](https://www.jsonrpc.org/specification)
over WebSocket. One text frame carries one message. The default address is
`ws://127.0.0.1:7700`; the path does not matter.

The Go types are in `src/pkg/protocol`. `src/cmd/agentctl` is a small
complete client.

## Rules

- **Log in first.** Every other method fails with `-32003` until then. A
  wrong token, or a minute without logging in, ends the connection.
- **Params are objects.** Unknown fields are an error.
- **Requests are answered one at a time, in order.** Events can arrive
  between a request and its reply, so match replies by `id`.
- An `id` is a string or a number. A request without one is carried out
  but gets no reply. Batches are not supported.
- A message from a client may be up to 1 MiB; a larger one ends the
  connection. Messages from the agent can be larger.
- Web pages from another host cannot connect.

## Example

```jsonc
→ {"jsonrpc":"2.0","id":1,"method":"auth.login","params":{"token":"..."}}
← {"jsonrpc":"2.0","id":1,"result":{"agent":{"id":"5f0c...","name":"Bob","computer":"Mac Mini"},
     "protocol_version":1,"default_model":"opus","models":["opus"]}}

→ {"jsonrpc":"2.0","id":2,"method":"session.attach","params":{"session":"main","create":true}}
← {"jsonrpc":"2.0","id":2,"result":{"session":"main","model":"opus"}}

→ {"jsonrpc":"2.0","id":3,"method":"session.send","params":{"session":"main","text":"How full is the disk?"}}
← {"jsonrpc":"2.0","id":3,"result":{"status":"starting","seq":1}}
← {"jsonrpc":"2.0","method":"session.event","params":{"session":"main","event":{"seq":2,"type":"turn_start",...}}}
```

## Methods

`?` marks an optional param.

| Method | Params | Result |
|---|---|---|
| `auth.login` | `token` | the same as `agent.info` |
| `agent.info` | | `agent` (`id`, `name`, `computer`), `protocol_version`, `default_model`, `models` |
| `tools.list` | | `tools`: list of `name`, `description` |
| `session.list` | | `sessions`: list of `session`, `model` |
| `session.create` | `session?`, `model?` | `session`, `model` |
| `session.delete` | `session` | `{}` |
| `session.attach` | `session`, `since?`, `create?`, `model?` | `session`, `model` |
| `session.detach` | `session` | `{}` |
| `session.send` | `session`, `text`, `mode?`, `model?`, `message_id?` | `status`, `seq` |
| `session.interrupt` | `session` | `status`, `seq` |
| `history.search` | `text`, `session?`, `limit?` | `matches`, `more` |

**The agent's identity.** `name` is what people call the agent and
`computer` what they call its machine; both can be changed in its config.
`id` is made once and never changes, so store that one.

**session.create** picks a random id if you give none. An id is 1 to 64
letters, digits, `_` or `-`.

**session.attach** starts sending you the session's events: first those
after `since` (default 0: all that are kept), then new ones as they happen.
With `create`, the session is made if it does not exist, using `model`. One
connection can attach to many sessions. Attaching again starts over from the
new `since`.

**session.send** gives the agent a message. It returns at once; the answer
arrives as events. `mode` says what happens if the agent is busy:

| `mode` | |
|---|---|
| `steer` (default) | handed over at the next checkpoint, after the current model or tool calls |
| `interrupt` | stop now, then handle this |
| `queue` | wait for the current turn to end, then start a new one |

`model` switches the session to that model from this message on. `status` is
`starting`, `at_checkpoint`, `interrupting` or `queued`.

**session.interrupt** stops the current turn. `status` is `interrupting`, or
`idle` if there was nothing to stop.

**history.search** finds a word or phrase in the saved conversations: messages,
tool inputs and tool output, also those since summarised for the model.
Upper and lower case are the same, and so are spaces and line breaks.
`session` limits it to one session; `limit` is 20 unless you set it, at most
100. The session used last comes first, and within one the newest match. `more`
says there were more. Each match has `session`, `line` (the line of that
session's `history.jsonl`), `from` (`user`, `agent`, `tool_call` or
`tool_result`), `tool` for the last two, and `text`: the match with some text
around it. It is an error if the agent does not save its sessions.

## Notifications

**session.event** has `session` and `event`. Each event has `seq`, `time` and
`type`:

| `type` | Other fields |
|---|---|
| `ack` | a client's message was accepted: `text`, `reason` (the `status` above), `id` (its `message_id`), `model`. Also sent for an interrupt, with no `text` |
| `turn_start` | the agent started working: `model` |
| `text_delta` | a piece of its answer: `text` |
| `tool_call` | `name`, `tool_use_id`, `input`; `model` if another model made the call while working on a task handed to it |
| `tool_result` | `name`, `tool_use_id`, `text` (the first 2000 bytes), `is_error`, `model` as above |
| `steered` | waiting messages were handed over mid-turn |
| `model` | the session switched to `model` |
| `compacted` | older messages were summarised to fit the context of `model`: `text` says how many |
| `error` | `text` |
| `turn_end` | `reason`: `done`, `interrupted`, `error`, `refusal`, `max_steps` or `restarted` |

`seq` only goes up. After a lost connection, attach with `since` set to the
last `seq` you saw and you miss nothing. Old events are merged or dropped
eventually, so expect gaps. Ignore types you do not know.

**session.detached** says you will get no more events of a `session`.
`reason` is `fell_behind` (you read too slowly: attach again with `since` set
to `last_seq`) or `closed` (it was deleted, or the agent is stopping).

## Errors

| Code | Meaning |
|---|---|
| `-32700` | not valid JSON |
| `-32600` | not a valid request |
| `-32601` | no such method |
| `-32602` | bad params, such as an unknown model |
| `-32603` | something failed in the agent |
| `-32001` | no such session |
| `-32002` | that session already exists |
| `-32003` | not logged in, or login refused |
