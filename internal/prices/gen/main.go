// Command gen writes history.json, the prices that agentlog comes with. Run it before a release:
//
//	go run ./internal/prices/gen <folder>
//
// The folder has LiteLLM's price file as it was on some days, as <YYYY-MM-DD>.json, and can
// have models.dev's as models.dev.json, for the last of these days. Days that history.json covers
// already are skipped.
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/happytoolin/agentlog/internal/prices"
)

const target = "internal/prices/history.json"

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: go run ./internal/prices/gen <folder>")
	}
	h := &prices.History{Models: map[string][]prices.Entry{}}
	if b, err := os.ReadFile(target); err == nil && len(b) > 0 {
		if err := json.Unmarshal(b, h); err != nil {
			log.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(os.Args[1], "20??-??-??.json")) // in order
	for i, f := range files {
		day := strings.TrimSuffix(filepath.Base(f), ".json")
		if day <= h.Through {
			continue
		}
		lite, err := os.ReadFile(f)
		if err != nil {
			log.Fatal(err)
		}
		var dev []byte
		if i == len(files)-1 {
			dev, _ = os.ReadFile(filepath.Join(os.Args[1], "models.dev.json"))
		}
		p, err := prices.Parse(lite, dev)
		if err != nil {
			log.Fatalf("%s: %v", f, err)
		}
		fmt.Println(day, len(p), "models,", h.Add(day, p), "changes")
	}
	b, err := json.Marshal(h)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(target, append(b, '\n'), 0o644); err != nil {
		log.Fatal(err)
	}
}
