# AgentTx

A small server that lets several AI agents share documents without silently overwriting each other's work, with a live arena that shows what happens.

Several agents read one document, think, then write it back. With last-write-wins, facts vanish and nobody gets an error. AgentTx makes every write say which version it read, refuses stale writes, and tells the agent who changed the document so it can re-read and retry.

![One race on both stores, with the incident report](docs/dashboard.png)

## What it does
- **Stale-write guard:** every write says which version it read (`If-Match`). If someone wrote in between, the write is refused with `409`, the current document and who changed it, so the agent can re-read and retry.
- **Merge additions** (opt-in per document): a stale write that only adds lines is put on top of the current document instead of being refused. A write that removes or rewrites a line is still refused.
- **Claims:** an agent announces what it is about to work on; others are told who holds it. Advisory leases that expire on their own; they never block writes.
- **Approval gate** (opt-in per document): a write that deletes lines is held for a human to approve or reject. Approving a write the document has since moved past comes back `stale`.
- **Kill switch:** stop an agent and every later write from it is refused.
- **History and trace:** for each version, who wrote it and which lines it added and removed; plus every read, write, refusal and hold in order.
- **Saved to disk** with `-data DIR`: one append-only log per document, restored on restart.
- **MCP server:** the same features as tools for coding agents (below).
- **Agents Collide** (`/arena`): a live page where scripted agents race through the real service under four rule sets.
- **Model agents:** `-model` runs real LLM agents (any OpenAI-compatible endpoint) against both stores; `-serve` lets the page run them.

## Run
    git clone https://github.com/Shubhikapradeep/agenttx && cd agenttx
    go test ./...
    go build -o agenttx .
    ./agenttx                     # http://127.0.0.1:8090  (walkthrough)  and  /arena
    ./agenttx -data ./data        # same, but documents survive a restart

    # real model agents, key from the environment, never on the command line
    AGENTTX_API_KEY=... ./agenttx -model openai/gpt-oss-20b -base-url https://api.groq.com/openai/v1 -agents 6 -runs 5
    # add -rewrite to let the model write back the whole document

## Use it from a coding agent (MCP)
Start the server, then give each agent its own MCP process with its own name. They share documents through the server.

    # Claude Code
    claude mcp add agenttx -- /path/to/agenttx -mcp -agent alice -url http://127.0.0.1:8090

    # any client that takes a JSON config (Cursor, Claude Desktop, ...)
    {"mcpServers": {"agenttx": {"command": "/path/to/agenttx", "args": ["-mcp", "-agent", "alice"]}}}

| Tool | What it does |
|---|---|
| `agenttx_read` | Read a document and its version |
| `agenttx_write` | Replace the document, based on the version you read. Refused if stale (you get who changed it); held if it deletes lines and the gate is on |
| `agenttx_append` | Add one line safely: re-reads and retries by itself |
| `agenttx_history` | Who wrote each recent version, and which lines it added and removed |
| `agenttx_list` | Every document with its version and number of lines |
| `agenttx_claim` / `agenttx_release` | Say what you are working on, so others pick something else |
| `agenttx_approval_status` | Check a held write: pending, approved, rejected or stale |

A stale write, as the agent sees it:

    refused (409): {"changedBy":["alice"],"current":{"version":1,"facts":["payment due in 30 days"]},
                    "error":"stale write: the document changed since you read it","yourVersion":0}

## HTTP API
| Request | |
|---|---|
| `GET /v1/docs` | List documents |
| `GET /v1/docs/{name}` | Read; the `ETag` header is the version |
| `PUT /v1/docs/{name}` with `If-Match: N` | Write `{"facts": [...]}`; `409` if stale, `202` if held |
| `GET /v1/docs/{name}/history?last=20` | Versions with author, lines added and removed |
| `PUT /v1/docs/{name}/policy` | `{"approve_removals": true}`, `{"merge_additions": true}`; only the fields you send change |
| `POST /v1/docs/{name}/claims`, `/release` | Claim or release a target |
| `GET /v1/approvals`, `POST /v1/approvals/{id}/approve` or `/reject` | The approval gate |
| `POST /v1/agents/{id}/stop`, `/resume` | Kill switch |
| `GET /v1/trace` | Everything, in order |

Agents name themselves with the `X-Agent` header.

## Agents Collide
![The gatekeeper rule: a rogue's delete waits for you](docs/arena.jpg)

Six scripted agents each add one line to a shared document. Pick the rules and watch what survives:
- **No walls:** last write wins; lines get erased.
- **Walls:** stale copies are turned back, so nothing is lost.
- **The pen:** agents take turns with a claim.
- **The gatekeeper:** one agent goes rogue and tries to delete everyone else's lines. The write waits for you to approve or reject it.

Click an agent during a match to stop it.

## Results so far
Model `gpt-oss-20b` through Groq, 6 agents, keyword check for whether a clause is in the final brief. Raw output is in `results/`.

| Setup | Last write wins | Versioned |
|---|---|---|
| Model adds one line (5 runs, agents start within 1s) | 5 of 30 clauses kept | 30 of 30, 38 stale writes blocked |
| Model rewrites the whole brief (5 runs, 1s) | 5 of 30 | 30 of 30, 0 clauses dropped by the model, 44 blocked |
| Model rewrites the whole brief (3 runs, 10s apart) | 4 of 18 | 16 of 18, 0 dropped; the 2 missing were agents that gave up on Groq's free-tier rate limit |

Read these with care: one model, a keyword check rather than a judge, few runs, and at 1s the agents all read the empty document, which is close to the worst case for last-write-wins. A version check did not make this model drop lines; it may with other models.

## What is real and what is scripted
- The server, the stale-write refusal, merging, claims, the approval gate, history, saving to disk and the MCP tools are real and tested.
- The agents in the walkthrough and in `/arena` are scripted. Only the runs under "Results" used a real model.
- Built with AI help; read `Write()` and `report.go` closely before relying on them.

## Limits
- This is optimistic concurrency (the same idea as HTTP ETags) packaged for agents, with a trace and some controls. It is not a new algorithm.
- One process. In memory by default; with `-data` each document is a log file. Who wrote each version, policies and claims are not saved, so after a restart older versions show as written "(before restart)".
- Agents identify themselves with the `X-Agent` header, which is a label, not authentication. Run it on localhost or behind your own auth.
- Claims are advisory. The approval gate only watches for deleted lines. Merging only handles pure additions; it does not merge edits to the same line.

Concurrency control for agents is an active research area (for example CoAgent, arXiv 2606.15376). This is an engineering project, not a claim of novelty.

## Next
- [x] Persist the service's documents with the existing log (`-data`)
- [x] Merge stale writes that only add lines (`merge_additions`)
- [ ] Save authors and policies across restarts
- [ ] Rewind and replay in the dashboard
- [x] Approvals and claims in the arena UI (gatekeeper rule, stop a tribute by clicking it)
