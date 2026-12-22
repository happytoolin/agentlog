package redact

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
)

// Fake keys are built at run time so the file itself holds nothing that looks like one.
func fake(prefix string, n int, alphabet string) string {
	var b strings.Builder
	b.WriteString(prefix)
	for i := range n {
		b.WriteByte(alphabet[(i*7+3)%len(alphabet)])
	}
	return b.String()
}

const alnum = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

type tc struct {
	name, in, secret, kind string
}

func cases() []tc {
	anth := fake("sk-ant-api03-", 90, alnum+"_-")
	oai := fake("sk-proj-", 120, alnum+"_-")
	oaiLegacy := fake("sk-", 48, alnum)
	gh := fake("ghp_", 36, alnum)
	pat := fake("github_pat_", 82, alnum+"_")
	aws := fake("AKIA", 16, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567")
	awsSecret := fake("", 40, alnum+"/+")
	goog := fake("AIza", 35, alnum+"_-")
	slack := "xoxb-" + fake("", 12, "0123456789") + "-" + fake("", 24, alnum)
	stripe := fake("sk_live_", 30, alnum)
	npm := fake("npm_", 36, alnum)
	hf := fake("hf_", 34, alnum)
	jwt := fake("eyJ", 30, alnum) + "." + fake("eyJ", 40, alnum) + "." + fake("", 43, alnum+"_-")
	bearer := fake("", 48, alnum+".-_")
	pem := "-----BEGIN OPENSSH PRIVATE KEY-----\n" + fake("", 64, alnum+"+/") + "\n" + fake("", 64, alnum+"+/") + "\n-----END OPENSSH PRIVATE KEY-----"
	return []tc{
		{"anthropic", "export ANTHROPIC_API_KEY=" + anth + "\nnext", anth, "anthropic"},
		{"anthropic after newline", "key:\n" + anth, anth, "anthropic"},
		{"openai", `{"key":"` + oai + `"}`, oai, "openai"},
		{"openai legacy", "OPENAI_API_KEY=" + oaiLegacy, oaiLegacy, "openai"},
		{"github", "token " + gh + " used", gh, "github"},
		{"github pat", "GH_TOKEN=" + pat, pat, "github"},
		{"aws", "aws_access_key_id = " + aws, aws, "aws"},
		{"aws secret", "aws_secret_access_key = " + awsSecret, awsSecret, "aws-secret"},
		{"aws secret json", `{"SecretAccessKey": "` + awsSecret + `"}`, awsSecret, "aws-secret"},
		{"google", "key=" + goog, goog, "google"},
		{"google ending in -", "key=" + goog[:38] + "-&x=1", goog[:38] + "-", "google"},
		{"slack", "SLACK_BOT_TOKEN=" + slack, slack, "slack"},
		{"stripe", "stripe " + stripe, stripe, "stripe"},
		{"npm", "//registry.npmjs.org/:_authToken=" + npm, npm, "npm"},
		{"huggingface", "HF_TOKEN=" + hf, hf, "huggingface"},
		{"jwt", "apikey: " + jwt, jwt, "jwt"},
		{"bearer", "curl -H 'Authorization: Bearer " + bearer + "' https://x", bearer, "bearer"},
		{"private key", "cat id\n" + pem + "\ndone", pem, "private-key"},
	}
}

// Text that looks close to a secret but is not one stays unchanged.
var clean = []string{
	"task-" + fake("", 40, "abcdef0123456789"),
	"disk-usage-analysis-for-the-whole-monorepo-build-cache",
	"run sk-learn tests",
	"sk-learn-pipeline-for-the-whole-data-team-and-more-words",
	"sk-" + strings.Repeat("a_b", 30),
	"xoxo-gossip-girl-season-one-episode",
	// Chance matches inside base64url data.
	`{"data":"` + fake("", 60, alnum) + "/AIza" + fake("", 60, alnum) + `"}`,
	`{"encrypted_content":"gAAAAAB` + fake("", 60, alnum+"_") + "-hf_" + fake("", 50, alnum) + `"}`,
	`{"signature":"` + fake("", 60, alnum+"_") + "-sk-" + fake("", 40, alnum) + "-AIza" + fake("", 60, alnum) + `"}`,
	"eyJhbGciOi is a JWT header prefix",
	"Authorization: Bearer $TOKEN",
	"AKIA is the AWS access key prefix",
	"ghp_ is a GitHub token prefix",
	"-----BEGIN PUBLIC KEY-----\nabc\n-----END PUBLIC KEY-----",
	"",
}

func TestString(t *testing.T) {
	for _, c := range cases() {
		for _, form := range []string{"text", "json"} {
			in := c.in
			if form == "json" {
				b, _ := json.Marshal(map[string]string{"text": c.in})
				in = string(b)
			}
			out := String(in)
			if strings.Contains(out, c.secret) || (form == "json" && strings.Contains(out, jsonBody(c.secret))) {
				t.Errorf("%s (%s): secret kept: %q", c.name, form, out)
			}
			if !strings.Contains(out, Marker(c.kind)) {
				t.Errorf("%s (%s): no %s marker: %q", c.name, form, Marker(c.kind), out)
			}
			if String(out) != out {
				t.Errorf("%s (%s): not idempotent", c.name, form)
			}
			if form == "json" && !json.Valid([]byte(out)) {
				t.Errorf("%s: redacted JSON is invalid: %s", c.name, out)
			}
		}
	}
	for _, s := range clean {
		if out := String(s); out != s {
			t.Errorf("changed clean text %q -> %q", s, out)
		}
	}
}

func jsonBody(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}

// DuckDB must redact exactly like Go: rows rewritten in the store and rows written at
// ingest have to come out the same.
func TestSQLMatchesGo(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var inputs []string
	for _, c := range cases() {
		b, _ := json.Marshal(map[string]string{"text": c.in})
		inputs = append(inputs, c.in, string(b))
	}
	inputs = append(inputs, clean...)
	for _, in := range inputs {
		var got string
		var hit bool
		if err := db.QueryRow("SELECT "+SQL("x")+", "+Matches("x")+" FROM (SELECT ?::VARCHAR AS x)", in).Scan(&got, &hit); err != nil {
			t.Fatal(err)
		}
		if want := String(in); got != want {
			t.Errorf("DuckDB and Go differ for %q:\n duckdb %q\n go     %q", in, got, want)
		}
		if hit != (String(in) != in) {
			t.Errorf("Matches=%v but String changed=%v for %q", hit, String(in) != in, in)
		}
	}
}

func TestConfigure(t *testing.T) {
	defer Configure(false, nil)
	if err := Configure(false, []string{`internal-[0-9]{6}`}); err != nil {
		t.Fatal(err)
	}
	if got := String("id internal-123456 x"); got != "id [REDACTED:custom-1] x" {
		t.Errorf("custom rule: %q", got)
	}
	fp := Fingerprint()
	Configure(false, nil)
	if Fingerprint() == fp {
		t.Error("fingerprint did not change with the rules")
	}
	Configure(true, nil)
	if s := cases()[0].in; String(s) != s {
		t.Error("disabled redaction changed text")
	}
	if err := Configure(false, []string{"("}); err == nil {
		t.Error("bad pattern accepted")
	}
}

// Candidate must hold for every value that String changes.
func TestCandidateIsSuperset(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, c := range cases() {
		b, _ := json.Marshal(map[string]string{"text": c.in})
		for _, in := range []string{c.in, string(b)} {
			var cand bool
			if err := db.QueryRow("SELECT "+Candidate("x")+" FROM (SELECT ?::VARCHAR AS x)", in).Scan(&cand); err != nil {
				t.Fatal(err)
			}
			if !cand {
				t.Errorf("%s: not a candidate: %q", c.name, in)
			}
		}
	}
}
