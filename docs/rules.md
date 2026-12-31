# Limiting what the agent may do

By default the agent runs any command you could, as the user it runs as.
There are three ways to limit it. The first two are enforced by the agent
itself: the model cannot argue with them. The third is guidance the model
is asked to follow.

## 1. Command lists

In `agent.yaml`, as [Go regular expressions](https://pkg.go.dev/regexp/syntax):

```yaml
commands:
  block:
    - '\bkubectl\b.*\bsecrets?\b'
    - '\b(shutdown|reboot|mkfs)\b'
    - '\brm\b.*\s-\w*[rR]'
  allow: []
```

- **block**: a command is refused if a pattern matches any part of it. Do not
  start patterns with `^`: `^rm` misses `sudo rm` and `/bin/rm`.
- **allow**: if there are any patterns, everything else is refused. A pattern
  must match the *whole* command, such as `git (status|log)( [^>]*)?`.
  Without the `[^>]`, `git log > file` would pass and write a file.
- Block wins over allow.

The agent reads the command line as a shell would and checks every command in
it separately: both sides of `|`, `&&` and `;`, those inside `$(...)`, and
those given to `sh -c` and `eval`. Quotes are removed first, so
`k"ube"ctl get secret` is seen as `kubectl get secret`. A line it cannot
parse is refused if there are any lists.

Try your lists without running anything:

```bash
agent check 'echo hi && kubectl get secrets'
```

**What the lists cannot do.** A block list stops honest mistakes and simple
tricks, not a determined attempt: the same thing can be done from a script the
agent writes, or with a variable (`x=kubectl; $x get secret`). An allow list is
much stricter, but only as tight as the programs on it: allowing `python3 .*`,
`make .*` or `find .*` allows nearly anything. For a limit that always holds,
take the access away: run the agent as a user of its own, or give it a
`kubeconfig` that cannot read secrets.

`commands: {enabled: false}` turns commands off.

## 2. Files

```yaml
files:                        # folders the file tools can reach
  - {path: ~/code, write: true}
  - {path: /var/log}          # read-only
block_files:                  # refused even inside those folders
  - '/\.env$'
```

These limit the file tools (`read_file`, `edit_file`, `write_file`,
`list_files`), which also always refuse the agent's own `agent.yaml`, rules file
and token. **They do not limit commands**, which can change files too. To
make them count, use an allow list of commands that do not write files.

## 3. Rules in your own words

Put a `RULES.md` next to `agent.yaml` (or name another file in `rules_file`):

```markdown
Don't try to read secrets, with kubectl or in any other way.
Ask me before changing anything in the production cluster.
```

It goes into the model's instructions, with a note to follow what you mean and
not look for a way around it. Models usually keep to such rules, but nothing
enforces them. Use it for what a pattern cannot express, alongside the lists.

All of these are read when the agent starts; restart it after a change.

Tool packages and plugins are programs you install, so none of this applies to
them.
