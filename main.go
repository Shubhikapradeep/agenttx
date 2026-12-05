package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"
)

//go:embed web/index.html
var page []byte

func main() {
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(page)
	})
	http.HandleFunc("GET /run", func(w http.ResponseWriter, r *http.Request) {
		n, err := strconv.Atoi(r.URL.Query().Get("agents"))
		if err != nil || n < 2 || n > 12 {
			n = 6
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]Result{
			"naive":     Simulate(&Naive{}, n, 60*time.Millisecond),
			"versioned": Simulate(&Versioned{}, n, 60*time.Millisecond),
		})
	})
	fmt.Println("AgentTx demo: http://127.0.0.1:8090")
	log.Fatal(http.ListenAndServe("127.0.0.1:8090", nil))
}
