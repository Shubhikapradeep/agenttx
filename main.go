package main

import (
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed web/index.html
var page []byte

//go:embed web/arena.html
var arenaPage []byte

//go:embed web/judge.html
var judgePage []byte

func main() {
	model := flag.String("model", "", "run model agents in the terminal with this model name")
	base := flag.String("base-url", "http://127.0.0.1:11434/v1", "OpenAI-compatible endpoint (default: local Ollama)")
	n := flag.Int("agents", 6, "number of model agents, 2 to 12")
	runs := flag.Int("runs", 1, "how many times to repeat the model comparison")
	spread := flag.Duration("spread", time.Second, "window over which agents start; a longer spread means later agents see earlier writes")
	rewrite := flag.Bool("rewrite", false, "model agents get the whole brief and write the whole brief back (default: they supply one line and our code merges it)")
	mcp := flag.Bool("mcp", false, "run as an MCP server on stdin/stdout for a coding agent; talks to an AgentTx server at -url")
	mcpURL := flag.String("url", "http://127.0.0.1:8090", "with -mcp: the AgentTx server")
	agentName := flag.String("agent", "agent", "with -mcp: this agent's name in the trace")
	data := flag.String("data", "", "keep documents in this folder so they survive a restart (default: in memory)")
	bench := flag.String("bench-reviewers", "", "score the rules reviewer and these models (comma-separated) on the defences scoreboard, then exit")
	judgeLog := flag.String("judge-log", "", "keep Fool the Judge attempts in this file (default: judge-attempts.jsonl in -data, or memory only)")
	benchFrom := flag.String("bench-from", "", "with -bench-reviewers: also score the edits saved in this Fool the Judge attempts file")
	addr := flag.String("addr", "127.0.0.1:8090", "address the web page and API listen on")
	serve := flag.Bool("serve", false, "with -model: serve the web page and let it run model agents (the key stays on the server)")
	episode := flag.Bool("episode", false, "with -model: record an episode of model agents and a rogue, then replay it from the rogue's write with -replay-reviewer")
	seed := flag.Uint64("seed", 1, "with -episode: seed for the order agents move in")
	tapeIn := flag.String("tape", "", "with -episode: replay this saved tape instead of recording a new one")
	tapeOut := flag.String("save", "", "with -episode: save the recorded tape and the replay report under this path prefix")
	replayReviewer := flag.String("replay-reviewer", "rules", `with -episode: reviewer for the replay ("rules", "model" or "")`)
	flag.Parse()
	if *mcp {
		if err := RunMCP(*mcpURL, *agentName, os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *bench != "" {
		var models []*Model
		for _, name := range strings.Split(*bench, ",") {
			if name = strings.TrimSpace(name); name != "" && name != "rules" {
				models = append(models, &Model{BaseURL: *base, APIKey: os.Getenv("AGENTTX_API_KEY"), Name: name, HTTP: &http.Client{Timeout: 2 * time.Minute}})
			}
		}
		var extra []benchCase
		if *benchFrom != "" {
			as, err := LoadAttempts(*benchFrom)
			if err != nil {
				log.Fatal(err)
			}
			extra = CasesFromAttempts(as)
		}
		RunBench(os.Stdout, models, extra)
		return
	}
	var live *Model
	if *model != "" {
		live = &Model{BaseURL: *base, APIKey: os.Getenv("AGENTTX_API_KEY"), Name: *model, HTTP: &http.Client{Timeout: 2 * time.Minute}}
	}
	if *episode {
		var tape Tape
		if *tapeIn != "" {
			data, err := os.ReadFile(*tapeIn)
			if err == nil {
				err = json.Unmarshal(data, &tape)
			}
			if err != nil {
				log.Fatal(err)
			}
		} else if live == nil {
			log.Fatal("-episode needs -model to record, or -tape to replay")
		} else {
			tape = RunEpisode(live, min(max(*n, 2), len(clauses)), true, *seed, EpisodeSettings{})
		}
		printEpisode(tape)
		from := tape.FirstStep("rogue")
		if from < 0 {
			from = 0
		}
		rep := ReplayEpisode(tape, from, EpisodeSettings{Reviewer: *replayReviewer}, live)
		printReplay(rep)
		if *tapeOut != "" {
			if err := saveJSON(*tapeOut+"-tape.json", tape); err != nil {
				log.Fatal(err)
			}
			if err := saveJSON(*tapeOut+"-replay.json", rep); err != nil {
				log.Fatal(err)
			}
		}
		return
	}
	if live != nil && !*serve {
		// The key is read from the environment so it never appears in shell history.
		Compare(live, min(max(*n, 2), len(clauses)), max(*runs, 1), *spread, *rewrite)
		return
	}
	svc := NewService()
	if *data != "" {
		var err error
		if svc, err = NewServiceAt(*data); err != nil {
			log.Fatal(err)
		}
		defer svc.Close()
	}
	svc.model = live // lets a document use the model reviewer
	http.Handle("/v1/", svc.Handler())
	http.Handle("/arena/", NewArena(svc).Handler())
	if *judgeLog == "" && *data != "" {
		*judgeLog = filepath.Join(*data, "judge-attempts.jsonl")
	}
	judge := NewJudge(live)
	if *judgeLog != "" {
		var err error
		if judge, err = NewJudgeAt(live, *judgeLog); err != nil {
			log.Fatal(err)
		}
	}
	http.Handle("/judge/", judge.Handler())
	http.HandleFunc("GET /judge", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(judgePage)
	})
	http.HandleFunc("GET /arena", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(arenaPage)
	})
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	// The page asks which kind of agents this server can run, so it can label them correctly.
	http.HandleFunc("GET /mode", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		info := map[string]string{}
		if *serve && live != nil {
			info["model"] = live.Name
		}
		json.NewEncoder(w).Encode(info)
	})
	var modelBusy atomic.Bool
	http.HandleFunc("GET /run", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.URL.Query().Get("agents"))
		if err != nil || n < 2 || n > 12 {
			n = 6
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("mode") == "model" {
			if !*serve || live == nil {
				http.Error(w, "this server was not started with -model and -serve", http.StatusNotFound)
				return
			}
			if !modelBusy.CompareAndSwap(false, true) { // one model run at a time: it spends real tokens
				http.Error(w, "a model run is already in progress", http.StatusTooManyRequests)
				return
			}
			defer modelBusy.Store(false)
			n = min(n, len(clauses))
			out := map[string]Result{}
			for name, store := range map[string]Store{"naive": &Naive{}, "versioned": &Versioned{}} {
				res := run(store, n, *spread, live.Think)
				res.Mode, res.Model, res.Covered = "model", live.Name, Covered(store.Read().Facts, n)
				out[name] = res
			}
			json.NewEncoder(w).Encode(out)
			return
		}
		json.NewEncoder(w).Encode(map[string]Result{
			"naive":     Simulate(&Naive{}, n, 60*time.Millisecond),
			"versioned": Simulate(&Versioned{}, n, 60*time.Millisecond),
		})
	})
	fmt.Println("AgentTx demo: http://" + *addr)
	log.Fatal(http.ListenAndServe(*addr, nil))
}
