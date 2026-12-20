# AgentTx plan

One product, one story: **a control room for AI agents, where you can watch them fail, stop it and prove the fix.**

Demo to aim for (30 seconds): an attack gets approved, you rewind in the trace, turn on a defence, replay, and it gets caught.

## Layers

| # | Layer | What it does | Phase | Status |
|---|---|---|---|---|
| 1 | Safe shared memory | Versioned store refuses stale writes | A | Done, public |
| 2 | Trace view | Who read and wrote what, when | A | Done, public |
| - | Durable log, incident reports | Restart-safe log, `At(version)`, why each fact was lost | A | Done, public (log not used by the demo server yet) |
| - | Story walkthrough | 7 steps: document, two readers, stale write, refusal, retry, then the race | A | Done, public |
| 3 | Real model agents | Writer agent and reviewer agent doing actual tasks | B | Started: writer in terminal mode; no reviewer yet |
| 4 | Rewind and replay | Go back to a step, change one thing, rerun and compare. Record model responses and replay them up to the change | B | Not started |
| 5 | Attack mode | Players try to get broken code past the reviewer; hidden tests decide ("Fool the Judge"), leaderboard | C | Not started |
| 6 | Defences scoreboard | Switch protections on and off, measure attack success. Headline result | C | Not started |

## Next steps, in order

- [x] A: `Write()`, tests, README with screenshot, publish
- [x] A: story walkthrough
- [x] B1: count clauses covered in the final brief, not only "line survived" (keyword check, not a judge of correctness)
- [x] B2: repeat 5 runs and report totals, raw output in `results/`
- [x] B3: show model runs in the page, with the right label (done locally 6 Dec: `-serve` flag; key stays on the server; toggle appears only when the server was started with `-model`; shows "clauses covered" next to lines kept; one model run at a time; not pushed)
- [x] Save who wrote each version and each document's policy next to the log (`<doc>.meta.json`), restored on restart; claims are short leases and are not saved (done locally 20 Dec, tested, not pushed)
- [ ] B4: model rewrites the whole document: does it drop facts even with version checks?
- [ ] B5: reviewer agent
- [ ] B6: rewind and replay
- [ ] C: attack mode, defences scoreboard, then a Layer8 event (needs hosted inference and a proper sandbox)

Don't start C before B is public.

## Other ideas noted earlier

- README GIF
- Kill-an-agent button
- SQLite storage
- Merge non-conflicting writes instead of refusing them

## Rules

- No Claude credit on commits. Push only when asked.
- Say what is real: the page's agents are scripted; AgentTx was built with AI help. `Write()` and `report.go` were written by Claude, so read them before presenting them.
- No novelty claim. Related: CoAgent (arXiv 2606.15376). Replay tools already exist; the combined idea has not been checked against prior work.
- Never print or commit API keys. Model runs read `AGENTTX_API_KEY`.

## Running model agents

```
set -a; source ~/.internagent/env; set +a
AGENTTX_API_KEY="$GROQ_API_KEY" go run . -model openai/gpt-oss-20b -base-url https://api.groq.com/openai/v1 -agents 6
```

Groq approved on 6 Dec (shares the internagent key's free limits). Ollama not wanted.

## Log

**6 Dec, first real run** (gpt-oss-20b, 6 agents, one run)

| Store | Lines kept | Lost | Blocked | Calls | Tokens | Time |
|---|---|---|---|---|---|---|
| Last write wins | 2 | 4 | 0 | 6 | 2,164 | 2s |
| Versioned | 6 | 0 | 12 | 18 | 7,502 | 14s |

Problem: "6 kept" overstates it. Shown the brief, some agents summarised other agents' lines instead of their own clause, so the final versioned document repeats facts and lacks the 30-day payment and India data clauses. The store kept every write; the content was wrong. Do not quote this run as "nothing lost". Fix in B1.

**6 Dec, B1 and B2** (prompt changed to "summarise only your clause"; gpt-oss-20b, 5 runs of 6 agents)

| Store | Clauses covered | Lines lost | Stale writes blocked | Errors |
|---|---|---|---|---|
| Last write wins | 5 of 30 | 25 | 0 | 0 |
| Versioned | 30 of 30 | 0 | 38 | 0 |

98 model calls, 35,940 tokens for both stores together. Raw output: `results/2026-12-06-gpt-oss-20b.txt`.

Read with care:
- Agents start within 1 second of each other, so almost all read the empty brief. That is close to the worst case for last write wins. Test staggered arrivals before generalising.
- Versioned costs extra model calls, one for each refused write.
- Coverage is a keyword check.
- An earlier 5-run attempt had 8 agents give up on rate limits (kept as `-ratelimited.txt`, not used). Retries now back off for up to 5 minutes.

**6 Dec, B2b: arrival spread** (6 agents, 3 runs each, `-spread` flag added)

| Spread | Last write wins: clauses covered | lines lost | Versioned: clauses covered | stale writes blocked |
|---|---|---|---|---|
| 1s (5 runs) | 5 of 30 | 25 | 30 of 30 | 38 |
| 10s | 15 of 18 | 3 | 18 of 18 | 5 |
| 30s | 16 of 18 | 2 | 18 of 18 | 2 |

Reading: loss falls sharply once agents arrive apart (5 of 30 at 1s vs about 15 of 18 at 10s), but last write wins still dropped clauses at 30s, and versioned writes lost none in any run. Only 3 runs per spread; one model; keyword coverage. Agent count not varied. Raw: `results/*-spread-*.txt`.

Not yet committed or pushed.

## Next up

- [x] B2b: vary arrival spread (done, 6 agents; agent count not varied yet)
- [x] B3: model runs in the page


Run the page with real model agents:
```
set -a; source ~/.internagent/env; set +a
AGENTTX_API_KEY="$GROQ_API_KEY" go run . -model openai/gpt-oss-20b -base-url https://api.groq.com/openai/v1 -serve -spread 3s
```
First check (4 agents, spread 3s, one run each): last write wins 2 of 4 clauses covered, 2 lines lost; versioned 4 of 4, 5 writes blocked. One run only; not a result.

## 6 Dec night: direction change
Two parts. (1) AgentTx is a real tool: `service.go`, HTTP API for shared documents with `If-Match` versions, stale-write refusal that names who changed it, stop/resume per agent, trace. Done locally, tests pass (`service_test.go`). Honest framing: this is optimistic concurrency (ETag) packaged for agents plus a trace; do not call it novel. (2) Agents Collide: the live arena on top of it (see ~/.claude/plans). Next: MCP wrapper, then arena M1. B4 rewrite grid running; results in `results/2026-12-06-rewrite-*`.

## 6 Dec night: claims and approvals (done locally, tests pass, live check on :8090)
- Claims: advisory leases per target, `POST /v1/docs/{name}/claims` (409 names the holder and seconds left), expire by themselves, only the holder can release. They do not block writes.
- Approval gate: `PUT /v1/docs/{name}/policy {"approve_removals": true}` holds any write that deletes lines (202 + approval id). Approve applies it only if the document has not moved (else `stale`); reject discards it. Additions are never held.
- MCP tools now: read, write, append, claim, release, approval_status (6).
- B4 result (rewrite mode, gpt-oss-20b): versioned 30/30 clauses and 0 dropped at 1s spread (5 runs); 16/18 at 10s spread with 2 missing from Groq rate limits, 0 dropped. Null result for one model.
- Next: arena M1 with the real UI; an approvals panel and claims shown live in it.

- 12 Dec 2026: pushed 8e525e9 (service, MCP server, arena, model runs). README credit line now says "Built with AI help" without naming the tool, per user. PLAN.md stays untracked.

## 12 Dec: arena approvals and stop (pushed 0b4444d)
- New rule "The gatekeeper": walls plus approve_removals; the last tribute is a rogue that tries to cut the document down to its own line. The held write shows in an "At the gate" panel with Approve / Reject.
- Seen in the browser: approving late came back stale (others wrote while it waited), so the version check still protected them; approving on time deleted 5 lines; rejecting kept all lines and the rogue then added its own line normally.
- Click a tribute to stop it (POST /v1/agents/{name}/stop); its write gets 403 and it leaves. Stops are cleared at the next match.
- Tests: arena_test.go (gate reject keeps every line; a stopped agent's line never lands). About 25s; skipped with -short.
- Next: B5 reviewer agent, or B6 rewind and replay (the 30-second demo needs B6).

## 12 Dec late: tool upgrades (pushed 40dbaef, plus c68a28a empty-doc fix)
- `-data DIR`: one log per document, restored on restart. Authors, policies and claims are not saved yet (older versions show "(before restart)").
- Policy `merge_additions` (opt-in): a stale write that only adds lines vs its base is merged on top; removals still 409. Policy PUT now changes only the fields sent; GET policy added.
- `GET /v1/docs` (list), `GET /v1/docs/{name}/history` (author, added, removed). MCP tools: 8 now (added agenttx_list, agenttx_history).
- Document names validated (1-120 printable chars).
- README rewritten: MCP setup for Claude Code / JSON clients, tool table, HTTP API table, arena section with screenshot.
- Next: save authors + policies across restarts; then B6 rewind and replay.
