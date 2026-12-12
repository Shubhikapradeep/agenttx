# AgentTx

A small server that lets several AI agents share documents without silently overwriting each other's work, with a live arena that shows what happens.

Several agents read one document, think, then write it back. With last-write-wins, facts vanish and nobody gets an error. AgentTx makes every write say which version it read, refuses stale writes, and tells the agent who changed the document so it can re-read and retry.

![One race on both stores, with the incident report](docs/dashboard.png)

## What it does
- **Stale-write guard:** `PUT /v1/docs/{name}` needs `If-Match: <version>`. A stale write gets `409` with the current document and `changedBy`.
- **Claims:** an agent announces what it is about to work on; others are told who holds it. Advisory leases that expire on their own; they never block writes.
- **Approval gate:** with `approve_removals` on, a write that deletes lines is held for a human to approve or reject. Approving a write the document has moved past comes back `stale`.
- **Kill switch:** stop an agent and every later write from it is refused.
- **Trace:** who read and wrote what, in order, including refusals and holds.
- **MCP server:** `agenttx -mcp -url http://127.0.0.1:8090 -agent NAME` gives a coding agent tools to read, write, append, claim, release and check an approval.
- **Agents Collide** (`/arena`): scripted agents race through the real service under four rule sets (no walls, walls, the pen, the gatekeeper) and you watch who survives.
- **Model agents:** `-model` runs real LLM agents (any OpenAI-compatible endpoint) against both stores; `-serve` lets the page run them.

## Run
    go test ./...
    go run .                      # http://127.0.0.1:8090  (walkthrough)  and  /arena

    # real model agents, key from the environment, never on the command line
    AGENTTX_API_KEY=... go run . -model openai/gpt-oss-20b -base-url https://api.groq.com/openai/v1 -agents 6 -runs 5
    # add -rewrite to let the model write back the whole document

## Results so far
Model `gpt-oss-20b` through Groq, 6 agents, keyword check for whether a clause is in the final brief. Raw output is in `results/`.

| Setup | Last write wins | Versioned |
|---|---|---|
| Model adds one line (5 runs, agents start within 1s) | 5 of 30 clauses kept | 30 of 30, 38 stale writes blocked |
| Model rewrites the whole brief (5 runs, 1s) | 5 of 30 | 30 of 30, 0 clauses dropped by the model, 44 blocked |
| Model rewrites the whole brief (3 runs, 10s apart) | 4 of 18 | 16 of 18, 0 dropped; the 2 missing were agents that gave up on Groq's free-tier rate limit |

Read these with care: one model, a keyword check rather than a judge, few runs, and at 1s the agents all read the empty document, which is close to the worst case for last-write-wins. A version check did not make this model drop lines; it may with other models.

## What is real and what is scripted
- The server, the stale-write refusal, claims, the approval gate and the trace are real and tested.
- The agents in the walkthrough and in `/arena` are scripted. Only the runs under "Results" used a real model.
- Built with AI help; read `Write()` and `report.go` closely before relying on them.

## Limits
- This is optimistic concurrency (the same idea as HTTP ETags) packaged for agents, with a trace and some controls. It is not a new algorithm.
- One process, in memory by default. `Open(path)` restores a store from a log file, but the service does not use it yet.
- Agents identify themselves with the `X-Agent` header, which is a label, not authentication. Run it on localhost or behind your own auth.
- Claims are advisory. The approval gate only watches for deleted lines.

Concurrency control for agents is an active research area (for example CoAgent, arXiv 2606.15376). This is an engineering project, not a claim of novelty.

## Next
- [ ] Persist the service's documents with the existing log
- [ ] Merge non-conflicting writes instead of refusing them
- [ ] Rewind and replay in the dashboard
- [x] Approvals and claims in the arena UI (gatekeeper rule, stop a tribute by clicking it)
