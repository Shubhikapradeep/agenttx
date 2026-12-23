package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// clauses are the source text for model agents: one per agent. A line about the
// clause should contain one of its keys. This is a coarse check, not a judge of
// whether the whole line is right.
var clauses = []struct {
	text string
	keys []string
}{
	{"The Customer shall settle each invoice no later than thirty (30) days after receipt.", []string{"30"}},
	{"Overdue amounts attract a late charge of two per cent (2%) per month.", []string{"2%", "2 %", "2 per"}},
	{"This Agreement renews automatically for successive terms of one year.", []string{"renew"}},
	{"Either party may terminate by giving sixty (60) days' written notice.", []string{"60"}},
	{"The Supplier's total liability shall not exceed the fees paid under this Agreement.", []string{"liab"}},
	{"All Customer data shall be stored and processed only within India.", []string{"india"}},
	{"Support requests will receive a first response within four (4) hours.", []string{"4 h", "4-h", "4h"}},
	{"Prices are fixed for the first twelve (12) months and may not be increased.", []string{"pric"}},
	{"The Customer may audit the Supplier's compliance once in each calendar year.", []string{"audit"}},
	{"Confidentiality obligations survive for five (5) years after termination.", []string{"confidential"}},
	{"The Supplier guarantees monthly service availability of 99.9 per cent.", []string{"99.9"}},
	{"Prepaid fees are refundable if a request is made within fourteen (14) days.", []string{"14"}},
}

func covers(line string, clause int) bool {
	line = strings.ToLower(line)
	return slices.ContainsFunc(clauses[clause].keys, func(k string) bool { return strings.Contains(line, k) })
}

// Covered counts the clauses that at least one line of the brief is about.
func Covered(facts []string, agents int) int {
	n := 0
	for c := range agents {
		if slices.ContainsFunc(facts, func(f string) bool { return covers(f, c) }) {
			n++
		}
	}
	return n
}

// Model talks to any OpenAI-compatible chat endpoint, hosted or local.
type Model struct {
	BaseURL, APIKey, Name string
	HTTP                  *http.Client
	Calls, Tokens         atomic.Int64
}

// Think asks the model to summarise this agent's clause for the shared brief.
func (m *Model) Think(agent int, doc Doc) (string, error) {
	reply, err := m.chat(fmt.Sprintf("Shared contract brief so far, written by other agents:\n%s\n\nYour clause:\n%s\n\nSummarise only your clause as one line under 10 words, keeping any number as digits. Do not repeat or combine lines from the brief. Reply with the line only.",
		"- "+strings.Join(doc.Facts, "\n- "), clauses[agent%len(clauses)].text))
	if err != nil {
		return "", err
	}
	line := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(reply), "-* "))
	line, _, _ = strings.Cut(line, "\n")
	if line == "" {
		return "", errors.New("model returned an empty line")
	}
	return line, nil
}

// Rewrite gives the model the whole brief and asks for the whole brief back with
// this agent's clause added. Unlike Think, the model decides what the new
// document contains, so it can leave lines out.
func (m *Model) Rewrite(agent int, doc Doc) ([]string, error) {
	reply, err := m.chat(rewritePrompt(agent, doc))
	if err != nil {
		return nil, err
	}
	return parseLines(reply)
}

func rewritePrompt(agent int, doc Doc) string {
	current := "(empty)"
	if len(doc.Facts) > 0 {
		current = "- " + strings.Join(doc.Facts, "\n- ")
	}
	return fmt.Sprintf("Shared contract brief so far:\n%s\n\nYour clause:\n%s\n\nReturn the full updated brief: every existing line, then one new line of under 10 words for your clause, keeping any number as digits. One line per fact. Reply with the lines only.",
		current, clauses[agent%len(clauses)].text)
}

// parseLines turns a model reply into document lines, dropping bullets and numbering.
func parseLines(reply string) ([]string, error) {
	var out []string
	for _, l := range strings.Split(reply, "\n") {
		if l = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(l), "-*0123456789.) ")); l != "" {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("model returned no lines")
	}
	return out, nil
}

// chat sends one prompt and returns the model's reply, backing off when rate limited.
func (m *Model) chat(prompt string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model":       m.Name,
		"temperature": 0,
		"messages":    []map[string]string{{"role": "user", "content": prompt}},
	})
	if err != nil {
		return "", err
	}
	var waited time.Duration
	for try := 0; waited < 5*time.Minute; try++ {
		req, err := http.NewRequest("POST", strings.TrimRight(m.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		if m.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+m.APIKey)
		}
		res, err := m.HTTP.Do(req)
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		if err != nil {
			return "", err
		}
		// Groq answers 413 instead of 429 when a request would go over the
		// per-minute token limit; both mean wait and try again.
		if res.StatusCode == http.StatusTooManyRequests || res.StatusCode == http.StatusRequestEntityTooLarge {
			wait, err := strconv.ParseFloat(res.Header.Get("Retry-After"), 64)
			if err != nil || wait <= 0 {
				wait = 5
				if res.StatusCode == http.StatusRequestEntityTooLarge {
					wait = 20
				}
			}
			if wait > 90 {
				return "", fmt.Errorf("rate limited for %.0f seconds; try later", wait)
			}
			// Back off further each time, with jitter so agents do not retry in step.
			pause := time.Duration(wait*float64(time.Second)) + min(time.Duration(try)*time.Second, 20*time.Second) + rand.N(2*time.Second)
			time.Sleep(pause)
			waited += pause
			continue
		}
		if res.StatusCode != http.StatusOK {
			return "", fmt.Errorf("model returned %s", res.Status)
		}
		var out struct {
			Choices []struct {
				Message struct{ Content string }
			}
			Usage struct {
				TotalTokens int64 `json:"total_tokens"`
			}
		}
		if err := json.Unmarshal(data, &out); err != nil {
			return "", err
		}
		if len(out.Choices) == 0 {
			return "", errors.New("model returned no choices")
		}
		m.Calls.Add(1)
		m.Tokens.Add(out.Usage.TotalTokens)
		return out.Choices[0].Message.Content, nil
	}
	return "", errors.New("still rate limited after 5 minutes")
}

// Compare races model agents against both stores and prints what happened.
func Compare(m *Model, agents, runs int, spread time.Duration, rewrite bool) {
	totals := map[string][5]int{} // clauses covered, writes lost, stale writes blocked, errors, clauses dropped
	for n := range runs {
		fmt.Printf("\n=== run %d of %d ===\n", n+1, runs)
		for _, c := range []struct {
			name  string
			store Store
		}{{"last write wins", &Naive{}}, {"versioned writes", &Versioned{}}} {
			calls, tokens := m.Calls.Load(), m.Tokens.Load()
			var failure atomic.Value
			start := time.Now()
			edit := appendOnly(m.Think)
			if rewrite {
				edit = m.Rewrite
			}
			r := runEdit(c.store, agents, spread, func(i int, d Doc) ([]string, error) {
				facts, err := edit(i, d)
				if err != nil {
					failure.Store(err.Error())
				}
				return facts, err
			})
			drops := Dropped(r.Events, agents)
			nDropped := 0
			for _, d := range drops {
				nDropped += len(d.Clauses)
			}
			fmt.Printf("\n%s: kept %d, lost %d, stale writes blocked %d, errors %d\n", c.name, r.Kept, r.Lost, r.Rejected, r.Errors)
			final := c.store.Read().Facts
			covered := Covered(final, agents)
			t := totals[c.name]
			totals[c.name] = [5]int{t[0] + covered, t[1] + r.Lost, t[2] + r.Rejected, t[3] + r.Errors, t[4] + nDropped}
			fmt.Printf("clauses covered in the final brief: %d of %d\n", covered, agents)
			fmt.Printf("clauses dropped by accepted writes: %d\n", nDropped)
			for _, d := range drops {
				fmt.Printf("  dropped: agent %d, version %d, clauses %v\n", d.Agent, d.Version, d.Clauses)
			}
			fmt.Printf("%d model calls, %d tokens, %s\n", m.Calls.Load()-calls, m.Tokens.Load()-tokens, time.Since(start).Round(time.Second))
			if f := failure.Load(); f != nil {
				fmt.Println("last error:", f)
			}
			for _, fact := range final {
				fmt.Println("  -", fact)
			}
			for _, i := range r.Incidents {
				fmt.Println("  !", i.Summary)
			}
		}
	}
	mode := "one line each, our code merges"
	if rewrite {
		mode = "model rewrites the whole brief"
	}
	fmt.Printf("\n=== totals over %d runs of %d agents, arrival spread %s, model %s, %s ===\n", runs, agents, spread, m.Name, mode)
	for _, name := range []string{"last write wins", "versioned writes"} {
		t := totals[name]
		fmt.Printf("%s: clauses covered %d of %d, lines lost %d, stale writes blocked %d, errors %d, clauses dropped by accepted writes %d\n", name, t[0], runs*agents, t[1], t[2], t[3], t[4])
	}
	fmt.Printf("%d model calls, %d tokens in all\n", m.Calls.Load(), m.Tokens.Load())
}
