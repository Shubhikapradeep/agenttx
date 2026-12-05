# AgentTx

Shared memory for AI agents that does not silently lose work.

Several agents read one document, think, and write it back. With
last-write-wins, facts vanish with no error. A versioned store should reject
stale writes so the agent retries.

![One race on both stores, with the incident report](docs/dashboard.png)

## What it does
- **Two stores, same race:** last-write-wins loses facts; the versioned store refuses stale writes and the agent retries.
- **Trace view:** who read which version, what was saved, blocked or overwritten.
- **Incident report:** for each lost fact, the write that removed it, built only from recorded events.
- **Durable log:** `Open(path)` restores the versioned store, discards a half-written last line, and `At(n)` returns an earlier version. The demo itself runs in memory.

## Run
    go test ./...
    go run .        # then open http://127.0.0.1:8090

## Limits
- Agents are scripted; no model is used yet.
- The check is on the whole document, so agents adding unrelated facts still retry.
- One process, one document.

Concurrency control for agents is an active research area (for example CoAgent,
arXiv 2606.15376). This is an engineering project, not a claim of novelty.

## Next
- [ ] Real model agents
- [ ] Merge non-conflicting writes instead of retrying
- [ ] Rewind and replay in the dashboard
