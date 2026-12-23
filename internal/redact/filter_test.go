package redact

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain lets the test binary act as a filter, so the tests need no other program.
func TestMain(m *testing.M) {
	mode := os.Getenv("TEST_FILTER")
	if mode == "" {
		os.Exit(m.Run())
	}
	in := bufio.NewReader(os.Stdin)
	for n := 1; ; n++ {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		var s string
		json.Unmarshal([]byte(line), &s)
		switch {
		case mode == "crash" && n == 3:
			fmt.Fprintln(os.Stderr, "model not found")
			os.Exit(1)
		case mode == "chatty":
			fmt.Println("Loading model")
		case mode == "silent":
			continue
		}
		b, _ := json.Marshal(strings.ReplaceAll(s, "Ada", "[REDACTED:person]"))
		fmt.Println(string(b))
	}
}

func useFilter(t *testing.T, mode string) {
	t.Helper()
	t.Setenv("TEST_FILTER", mode)
	if err := SetFilters([]Filter{{Name: "names", Command: os.Args[0]}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { SetFilters(nil) })
}

func TestFilter(t *testing.T) {
	useFilter(t, "names")
	for in, want := range map[string]string{
		"":                "",
		"Hi Ada\nand Bob": "Hi [REDACTED:person]\nand Bob",
		// Names of fields and what a line is stay. JSON inside a string is one text per value.
		`{"type":"Ada","Ada":"x <b>Ada</b>","n":[1,"Ada",{"id":"Ada"}],"out":"{\"by\":\"Ada \\\"A\\\"\"}"}`: `{"type":"Ada","Ada":"x <b>[REDACTED:person]</b>","n":[1,"[REDACTED:person]",{"id":"Ada"}],"out":"{\"by\":\"[REDACTED:person] \\\"A\\\"\"}"}`,
	} {
		got, err := Full(in)
		if err != nil || got != want {
			t.Errorf("Full(%q)\n got %q, %v\nwant %q", in, got, err, want)
		}
	}
	// More text than the pipes hold: writing and reading must not wait for each other.
	var many []string
	for i := range 3000 {
		many = append(many, fmt.Sprintf("%d Ada %s", i, strings.Repeat("x", 200)))
	}
	b, _ := json.Marshal(many)
	got, err := Full(string(b))
	if err != nil || strings.Contains(got, "Ada") || strings.Count(got, "[REDACTED:person]") != 3000 {
		t.Fatalf("many lines: %v", err)
	}
}

func TestFilterFails(t *testing.T) {
	defer func(d time.Duration) { filterWait = d }(filterWait)
	for mode, want := range map[string]string{"crash": "model not found", "chatty": "Loading model", "silent": "no answer"} {
		useFilter(t, mode)
		filterWait = 30 * time.Second
		if mode == "silent" {
			filterWait = 300 * time.Millisecond
		}
		for range 2 { // it stays failed
			out, err := Full(`["a1","a2","a3","a4"]`)
			if out != "" || !errors.Is(err, ErrFilter) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: got %q, %v", mode, out, err)
			}
		}
	}
}
