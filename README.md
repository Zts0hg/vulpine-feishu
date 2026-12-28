# Vulpine for Feishu

Install this service package to run development tasks from a self-built Feishu bot. A single Vulpine process on the development computer manages the projects, model, worktrees, permissions and task queue. The adapter connects to Feishu, checks project access and presents the responses. It uses an outbound WebSocket connection and needs no public HTTP listener.

## Build and install

Build on the target platform with Go 1.25 or newer. The deployment computer needs Git, Vulpine with service protocol 1, an unattended model configuration and the built package. With GNU Make and a POSIX shell, run `make build` from this repository. The build uses Go's target OS to select `bot.exe` on Windows or `bot` on Unix and writes a matching manifest in `dist`.

Without make on Unix, create an empty `dist` directory, run `go build -trimpath -o dist/bot .` and copy `vulpine-package.json` beside the binary. Preserve executable permissions.

Without make on Windows, start with an empty `dist` directory and run these commands in PowerShell. They update only the packaged copy of the manifest.

```powershell
go build -trimpath -o dist/bot.exe .
if ($LASTEXITCODE -ne 0) { throw "Bot build failed" }
$manifest = Get-Content -Raw -Encoding UTF8 ./vulpine-package.json | ConvertFrom-Json
$manifest.service.command = @("./bot.exe")
[System.IO.File]::WriteAllText("$PWD/dist/vulpine-package.json", ($manifest | ConvertTo-Json -Depth 8))
```

Install the directory containing just the binary and its manifest.

```sh
vulpine package install --scope user --path ./dist
vulpine package list
```

Installation does not start the service. Stop and restart the running service to use an updated package.

## Prepare projects and permissions

Create the two files under the service account. On Unix-like systems the following example sets private permissions. Copy the examples only on first setup.

```sh
umask 077
dir="$HOME/.vulpine/services/feishu"
mkdir -p "$dir"
cp -n host.example.json "$dir/host.json"
cp -n channel.example.json "$dir/channel.json"
```

- Edit [host.example.json](host.example.json)'s copy. Each project name must identify an existing absolute Git checkout with a commit. A new session gets an independent worktree and branch at that commit. Unsaved edits and uncommitted changes stay in the original checkout.
- Keep `personalSkills`, `personalMCP` and `personalPackages` empty unless a project needs explicitly named personal resources. Project-authorized resources use the Vulpine policy. Session history, working memory and compaction stay with that session. No automatic cross-session memory runs during remote or local control.
- Four tasks run concurrently by default. Each session executes one task at a time in arrival order. The three default 1,800-second limits cover queueing, cumulative active execution and each separate wait for a human. Waiting for a response pauses the execution clock. `maxTurns` uses the host setting when left at zero.
- Edit [channel.example.json](channel.example.json)'s copy. `groups` maps each group chat ID to one host project. `users` maps each project to its list of permitted user open IDs. An absent or empty list grants nothing. Both group and private messages require membership. Start with `{"groups":{},"users":{}}` if you still need to collect IDs. Restart after changing settings.
- Trust the service account, repositories, selected extensions and chat membership. An independent worktree does not isolate a shell from other resources accessible to that account. Group participants can see the messages, tool summaries and decision cards posted there. Bind only groups whose audience may see the project's work.

## Configure the Feishu app

1. Create a self-built app in the Feishu developer console and enable its bot. Make the app available to the intended users. Grant permissions to receive private messages and group mentions, send messages as the bot, reply and update its shared cards.
2. Use long-connection delivery for events and callbacks. Subscribe to `im.message.receive_v1` and the current `card.action.trigger` callback. Register the bot in each bound group. Publish the necessary app version and obtain tenant approval where required. A visible chat mention must resolve to the bot's open ID.
3. Configure the host model for unattended use in Vulpine. Set `FEISHU_APP_ID` and `FEISHU_APP_SECRET` through the service account's environment or secret manager. Keep them out of the JSON files, shell history and source control. The app ID must match the deployment's stored channel state.
4. Run the foreground command below. If the console requires an established connection before saving a subscription, start the service with the permissions and credentials first, then finish the subscription settings.

```sh
vulpine service start feishu
```

The host reports readiness and the number of configured projects after bot identity lookup and connection. Verify that it names both projects by count. Use the operating system's supervisor for persistent operation. Ctrl+C or a termination signal shuts down the foreground host. A temporary network loss triggers reconnection. On restart the host reports interrupted tasks, expires pending decisions and keeps the worktrees. Inspect existing changes before submitting a replacement task.

## Back up and restore a channel

Stop the service before copying its data. Keep `channel-state.json` and the empty `channel-state.json.initialized` marker beside `channel.json` in the same private backup as the host state, worktrees and session histories. The adapter creates the marker after its first successful state write or when it opens a valid older state file.

If the marker survives but `channel-state.json` is missing, startup stops to prevent a topic from following the sender's current selection. Restore both files from the matching backup before restarting. Keep the marker in place during recovery. Losing both files looks like a new channel and makes earlier topic mappings unavailable.

## Use the bot

Use actual mentions in groups, including for commands and replies. Private messages need no mention. The example names below match the local configuration examples.

| Intent | Message or action |
|---|---|
| Discover an identity before enrollment | `/whoami` in private returns your open ID. `@Vulpine /whoami` in a group returns the group ID. |
| Choose a project in private | `/project` opens a picker. `/project server` selects a configured name. Resend your task after selection. A sole eligible project is automatic on first use. |
| Start a feature | `@Vulpine /new 登录` creates and selects a session. The first ordinary task can also create a session automatically. |
| Choose a default | `@Vulpine /session` or `@Vulpine /session 登录`. Each group member has a personal selection. With multiple sessions and no explicit selection, choose and resend. |
| Continue a specific feature | Reply to a message or post in its topic with an actual bot mention. This targets that session for one turn and leaves the personal selection unchanged. |
| Answer a question | Choose an option or enter a free-text answer on the question card. For a multi-select question, submit all chosen labels together in the text field. |
| Review a tool request | Check the operation, risk and reason. Allow once or deny with optional feedback. The initiator alone can act, including in a group. A prohibited operation cannot be approved. |
| Cancel work | The initiator can use the progress card to cancel queued or active work. Changes already made remain. Final answers arrive separately, in numbered parts when needed. |
| Archive or restore | Use `/session` to archive idle sessions and the archived view to restore them. The history, branch and directory remain. Operators handle cleanup. |

If a new topic is still waiting for a session, resend your message when the bot responds or reply directly to a message from the intended session.

Large project and session lists use numbered cards. Each page remains active until you act on that card or request a new list. After switching private projects, reopen `/session` in the selected project. A session's selection and archive buttons stay together. Every page offers the archived view when archived sessions exist.

### Continue on the service computer

Use the same OS account and choose a session by list or by its ID.

```sh
vulpine service sessions
vulpine service takeover SESSION_ID
```

Takeover pauses admissions and waits for accepted work. Enter `/withdraw` while waiting to cancel the request. On attachment the terminal opens the session's worktree and displays existing conversation history. Local exchanges stay in the terminal. Use `/handoff` or the normal exit prompt to review the destination and consent to return. Subsequent replies may use local context. Wait for service confirmation before resuming in Feishu. A declined return or interrupted terminal leaves the session paused and recoverable from the computer.

## Verification

Run these commands from the package repository. The offline test assumes the pinned Go modules of both projects are already cached. The full restart exercise uses POSIX signal handling and requires a POSIX host with Python 3.9+, Git, a shell and an explicit path to the Vulpine source checkout. On Windows, use the package build above and the operator acceptance guide to check the installed service.

```sh
GOPROXY=off go test ./...
GOPROXY=off go test -tags fixture ./...
GOPROXY=off go test -race ./...
GOPROXY=off go vet ./...
python3 -B offline_test.py /path/to/vulpine
```

The Python exercise builds the host and a test-only bot, installs it into a temporary home and uses loopback sockets for both the model and the platform. The fixture build is compiled with `-tags fixture` and accepts only a `127.0.0.1:port` in the test channel file. The standard build excludes this transport. The Go tests also exercise the production WebSocket and REST paths against a local simulator, including reconnection and fragmented events.

See the [operator acceptance guide](ACCEPTANCE.md) for tenant checks and failure handling. Offline checks cannot establish live card rendering, tenant permissions or network availability.

## Implementation boundaries

`protocol.go` exchanges versioned JSON lines with Vulpine. `channel.go` checks authorization and restores message references. `presentation.go` creates cards and correlates decisions to the original chat, sender, message, request and task. The sidecar `channel-state.json` retains message and topic references, pending source IDs in intake order, card message IDs and recent result delivery IDs. Before accepting new work after a restart, the adapter asks the host to resolve unfinished references without replaying the inputs. A pending direct reply takes precedence over older root or topic links. Keep it private alongside the host state. One-time action tokens stay in memory. Each approval, denial and clarification response has a short submission deadline. Vulpine rejects decisions delivered too late. This deadline starts after the click and is separate from the operator's human response limit. Host admission deduplicates message IDs for at least 24 hours. Result receipts and execution outcomes are separate.

`live.go` uses the Feishu Go SDK for typed events and authenticated messaging. `connection.go` and `frame.go` implement a cancellable connection with `x/net/websocket` and `protowire` using the SDK's binary frame schema. The pinned SDK's own WebSocket loop cannot be stopped through its context after a successful start. The Go module is independent of the Vulpine source and runtime.
