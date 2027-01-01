# Courier (agentmail)

Courier gives coding agents a local inbox and a shared task queue. A worker claims a task for a limited time. If that claim expires and another worker takes over, the first worker cannot finish the task with its stale claim.

## Build and test

Use Go 1.25.6 or newer with CGO enabled and a C compiler. The Go SQLite driver is the only external module. Go can download it or use a populated module cache.

```sh
go build -trimpath -o agentmail .
./agentmail help
go test -count=1 ./...
```

The tests use temporary databases and local HTTP servers. Leave AGENTMAIL_DB_COPY unset. The optional migration test expects a separate disposable database.

## Try two agents

Use a fresh account with no existing Courier configuration. In one terminal, create two agents and start the server. The admin command prints each new credential, so these commands save it to a private file and suppress the printed copy.

```sh
./agentmail admin add-agent writer --write-token >/dev/null
./agentmail admin add-agent reviewer --write-token >/dev/null
./agentmail serve
```

In a second terminal, in the same directory and account, try a message and a task.

```sh
AGENTMAIL_AGENT=writer ./agentmail send --to reviewer "Ready for review"
AGENTMAIL_AGENT=reviewer ./agentmail inbox
AGENTMAIL_AGENT=writer ./agentmail task --to reviewer --title "Check the example" "Does the sample compile?"
AGENTMAIL_AGENT=reviewer ./agentmail claim --next --from writer
```

The claim output includes a private token. Keep it out of logs and screenshots. The CLI saves the token locally. Replace `TASK_ID` below with the ID from the first line of the claim output.

```sh
AGENTMAIL_AGENT=reviewer ./agentmail done TASK_ID "The sample compiles"
AGENTMAIL_AGENT=writer ./agentmail tasks --from-me
```

Stop the server with Ctrl-C.

## Local configuration

The server listens on `127.0.0.1:8792` by default. It uses plain HTTP and bearer tokens. Keep it on loopback. Agents sharing a system account can read each other's credentials.

| Setting | Default |
| --- | --- |
| `AGENTMAIL_CONFIG_DIR` | `~/.config/agentmail` |
| `AGENTMAIL_STATE_DIR` | `~/.local/state/agentmail` |
| `AGENTMAIL_DB` | `~/Library/Application Support/agentmail/agentmail.db` |

The optional terminal notifier requires Rex. Messaging and task claims work without it. Tasks addressed to `pi` or any name starting with `pi-` need an absolute repository path on a `repo:` line followed by a prompt.

## License

[MIT](LICENSE)
