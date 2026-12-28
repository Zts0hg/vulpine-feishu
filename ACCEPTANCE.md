# Operator acceptance guide

Use this checklist in a designated **test tenant** only after approval for a real deployment. The automated exercise uses a loopback transport and a local model. It does not send Feishu messages.

Prepare disposable Git projects called `client` and `server`, each with a committed baseline and a harmless uncommitted file. Use a test account with access to both projects (Wang), a second account with access only to client (Li), an unlisted user, two bound groups and one unbound group. Follow the [setup instructions](README.md). Use separate sessions for destructive or interruption checks and preserve their files until review finishes. Never post credentials or sensitive input in a shared group.

## A · Installation and access

| Case | Check | Expected observation |
|---|---|---|
| A1 | Install the package and list it without starting the service. | The user selection includes `feishu`. No connection opens. |
| A2 | Omit each credential in turn, then set both and run `vulpine service start feishu`. | Errors name the missing variable without its value. The successful foreground process reports a connection and two projects. |
| A3 | Send `/whoami` privately as the unlisted user. | Only the caller's user ID is returned. |
| A4 | Mention the bot with `/whoami` in the unbound group. | Only the group's ID is returned. |
| A5 | Send tasks as the unlisted user and in the unbound group. | Access is refused. No new session appears in `vulpine service sessions`. |
| A6 | Mention a colleague or send ordinary group text. | No bot response or history entry appears. |

## B · Project routing

| Case | Check | Expected observation |
|---|---|---|
| B1 | Mention the bot in each bound group and ask it to identify a committed fixture file. | Each answer reflects its own project and arrives in the originating group. |
| B2 | Send Li's first private task. | Client is selected immediately. |
| B3 | Send Wang's first private task and choose client on the card. | Only allowed projects appear. The bot asks for resubmission. The original request never runs automatically. |
| B4 | Use `/project`, then `/project server` and restart. Revoke access to server and restart again. | The choice survives the first restart. The next message after revocation prompts a new permitted choice. Restore grants for later checks. |
| B5 | While a client task waits for a response, switch to server. | The original decision and result retain client attribution. |
| B6 | Mention the bot with `/project server` in the client group. | The bot explains the fixed binding and leaves it unchanged. |

## C · Parallel features

For every group message below, include a real mention of the bot. Also repeat selection privately without the mention.

| Case | Check | Expected observation |
|---|---|---|
| C1 | Send two ordinary requests in a fresh chat. | They use one automatically created session. |
| C2 | In another group create `/new login` and `/new payment`. | Distinct IDs, branches and worktrees start from committed HEAD. Neither includes the uncommitted fixture file. |
| C3 | Choose login on `/session` and payment via `/session payment`. | Only this sender's selection changes. |
| C4 | Have Li send a plain task with multiple sessions and no explicit choice. | A picker appears. Li must resend after choosing. |
| C5 | Have Li reply to an earlier login message and continue in its topic. | Context is shared with the login session. Li is the new initiator. While the first route remains unresolved, a follow-up requests resubmission. It never starts work in Li's personal default. |
| C6 | Select login, reply to payment once and send a fresh task. | Only the reply uses payment. The next task uses login. |
| C7 | Keep one decision pending while the other session works. | Progress cards, results, files and conversation histories remain separate. |
| C8 | Archive an idle session via `/session`, then restore it from the archived view. Attempt an archive during work or local control. | History, worktree and changes survive. Busy or locally controlled sessions cannot be archived. Switch private projects with a list open. The previous list must expire on use. |

## D · Decisions

| Case | Check | Expected observation |
|---|---|---|
| D1 | Ask for a development task with tool calls. | One progress card updates in place with project, session ID, initiator and tool status. |
| D2 | Submit a question choice, then free text on the next question. For a multi-select prompt, submit all chosen labels together. | Each answer reaches its own task. An unauthorized click does nothing. |
| D3 | Request a harmless shell write in the worktree. Review operation, reason and risk before allowing once. | The file appears only there. Another request needs its own permission. Repeated clicks do not grant further authority. |
| D4 | Deny another operation and give feedback. Have a colleague try to approve it. | The operation never executes. The reason reaches the task. The colleague is refused. |
| D5 | Cancel both a queued and a running task as their initiator. | The queued task never starts. Existing changes from the active task remain. |
| D6 | Ask for a long numbered text response with Unicode. | The card reaches completion. Separate final messages reconstruct the answer in order with no missing content. |

## E · Local control

| Case | Check | Expected observation |
|---|---|---|
| E1 | Run `vulpine service sessions` under the same OS account. | Each row identifies project, chat, session, state and worktree. |
| E2 | With accepted tasks pending, start takeover by list or ID. Try `/withdraw`, then request again. | New intake pauses immediately. Withdrawal restores it. A granted takeover enters the worktree after earlier tasks finish. |
| E3 | Send one new request there and another to a different session. | The controlled session reports its pause and queues nothing. Other sessions continue. |
| E4 | Read previous history and make a local change. | Prior files and context remain. Feishu receives no local transcript. |
| E5 | Enter `/handoff` and review the destination and context warning before entering `yes`. | The host confirms release. The original chat receives an availability notice. A follow-up uses the same session. |
| E6 | Exit without consenting, then test a lost terminal connection. | Both leave admission paused. A new local takeover can recover and later return the same session. |

## F · Interruption and recovery

| Case | Check | Expected observation |
|---|---|---|
| F1 | Shorten one test limit at a time in `host.json`, restart and exceed it. Restore the defaults afterward. | Queue timeout prevents execution. Active timeout preserves prior changes. Human timeout expires the card. A human wait consumes no active time. |
| F2 | Use a controlled test operation whose cancellation takes time. | The affected session waits for local operations to return. Other sessions continue. Cancel an external MCP call or let it time out. After the local call returns, check the explicit warning that external effects are unconfirmed. Another task and takeover can proceed without a manual unlock. Disconnect the terminal during a local MCP call and reattach. Verify the warning is available locally and the local transcript stays private. |
| F3 | Interrupt connectivity, then restart while a task is waiting. Inspect earlier cards and consult the offline duplicate-delivery check. | The connection recovers. Restart reports interruption and invalidates old cards. If a card update fails temporarily, the next delivery can finish it without repeating already recorded text. A duplicate message ID does not rerun work within 24 hours. |
| F4 | Stop the foreground command by Ctrl+C or a termination signal. | Intake stops. The child exits and files, history and branches remain. No automated commit, push or cleanup occurs. |

After any delivery error inspect the original session and worktree before deciding whether to send another task. A transport error alone does not establish whether the original operation ran. Keep service records and worktrees together during recovery. Review and remove disposable test resources manually after verification.
