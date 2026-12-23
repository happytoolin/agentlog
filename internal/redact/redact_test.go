package redact

import (
	"database/sql"
	"encoding/json"
	"os"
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

func configure(t *testing.T, o Options) {
	t.Helper()
	if err := Configure(o); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Configure(Options{}) })
}

func TestConfigure(t *testing.T) {
	fp := Fingerprint()
	configure(t, Options{Patterns: []string{`internal-[0-9]{6}`}})
	if got := String("id internal-123456 x"); got != "id [REDACTED:custom-1] x" {
		t.Errorf("custom rule: %q", got)
	}
	if Fingerprint() == fp {
		t.Error("fingerprint did not change with the rules")
	}
	configure(t, Options{Patterns: []string{`internal-[0-9]{6}`}, Allow: []string{`^internal-0`}, Skip: []string{"github"}})
	in := "internal-012345 internal-123456 " + cases()[4].in
	if got := String(in); got != "internal-012345 [REDACTED:custom-1] "+cases()[4].in {
		t.Errorf("allow and skip: %q", got)
	}
	configure(t, Options{Off: true})
	if s := cases()[0].in; String(s) != s {
		t.Error("disabled redaction changed text")
	}
	for _, o := range []Options{{Patterns: []string{"("}}, {Presets: []string{"x"}}, {Skip: []string{"x"}}, {Files: []string{"/none"}}} {
		if Configure(o) == nil {
			t.Errorf("bad options accepted: %+v", o)
		}
	}
}

// Every secret must go from the text and from the raw JSON line, also when the line holds
// the output of a tool that is JSON itself.
func TestSetsInJSON(t *testing.T) {
	configure(t, Options{Presets: Presets, Patterns: nil})
	gitlab := fake("glpat-", 20, alnum)
	vault := fake("hvs.", 95, alnum)
	for kind, c := range map[string][2]string{
		"gitlab-pat":          {"GITLAB=\"" + gitlab + "\"\n", gitlab},
		"vault-service-token": {"token: '" + vault + "'\n", vault},
		"email":               {"mail\nada.byron@analytical.org, thanks", "ada.byron@analytical.org"},
		"credit-card":         {"card 4111 1111 1111 1111\n", "4111 1111 1111 1111"},
		"iban":                {"pay GB82 WEST 1234 5698 7654 32 now", "GB82 WEST 1234 5698 7654 32"},
		"us-ssn":              {"ssn\t219-09-9999", "219-09-9999"},
		"phone":               {"call\n+44 20 7946 0958 or (415) 555-0132", "555-0132"},
	} {
		inner, _ := json.Marshal(map[string]string{"out": c[0]})
		outer, _ := json.Marshal(map[string]any{"text": string(inner), "n": 4111111111111111})
		for form, in := range map[string]string{"text": c[0], "json": string(inner), "nested": string(outer)} {
			out := String(in)
			if strings.Contains(out, c[1]) || !strings.Contains(out, Marker(kind)) {
				t.Errorf("%s (%s): %q", kind, form, out)
			}
			if form != "text" && !json.Valid([]byte(out)) {
				t.Errorf("%s (%s): invalid JSON: %s", kind, form, out)
			}
			if form == "nested" && !strings.Contains(out, "4111111111111111") {
				t.Errorf("%s: a JSON number was changed: %s", kind, out)
			}
			if again := String(out); again != out {
				t.Errorf("%s (%s): not idempotent: %q", kind, form, again)
			}
		}
	}
}

func TestSetsKeepOrdinaryText(t *testing.T) {
	configure(t, Options{Presets: Presets})
	for _, s := range append([]string{
		"git@github.com:org/repo.git", "noreply@github.com", "logo@2x.png", "react@18.2.0", "user@example.com",
		"@types/node", "2026-12-23 10:11:12", "id 1766482272123456", "4111 1111 1111 1112", "127.0.0.1:8080",
		"3f2b8a10-7c1d-4e55-9a0b-1c2d3e4f5a6b", "+1234 lines, -567", "a-555-123-4567", "GB82 WEST 1234 5698 7654 33",
		"commit " + fake("", 40, "abcdef0123456789"), `{"n":4111111111111111}`,
	}, clean...) {
		if out := String(s); out != s {
			t.Errorf("changed %q -> %q", s, out)
		}
	}
}

func TestGitleaksFile(t *testing.T) {
	p := t.TempDir() + "/rules.toml"
	os.WriteFile(p, []byte(`
[extend]
useDefault = true
disabledRules = ["gitlab-pat"]
[[rules]]
id = "acme"
regex = '''acme_(\w{8})'''
keywords = ["acme_"]
entropy = 2
[[rules.allowlists]]
stopwords = ["sample"]
`), 0o600)
	configure(t, Options{Presets: []string{}, Files: []string{p}})
	for in, want := range map[string]string{
		"x acme_a1b2c3d4":         "x acme_[REDACTED:acme]",
		"x acme_aaaaaaaa":         "x acme_aaaaaaaa", // entropy
		"x acme_sample12":         "x acme_sample12", // allowlist
		fake("glpat-", 20, alnum): fake("glpat-", 20, alnum),
	} {
		if got := String(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// Searching only around the hints must find what a search of the whole text finds.
func TestWindows(t *testing.T) {
	configure(t, Options{Presets: Presets})
	var texts []string
	for _, c := range cases() {
		texts = append(texts, strings.Repeat("some words, ", 900)+c.in+strings.Repeat(" key token 12 ", 900)+c.in)
	}
	near := make([]string, len(texts))
	for i, s := range texts {
		near[i] = String(s)
	}
	bounded := 0
	for i := range active.rules {
		if active.rules[i].reach > 0 {
			bounded++
		}
		active.rules[i].reach = 0
	}
	if bounded < 150 {
		t.Errorf("only %d rules have a limit", bounded)
	}
	for i, s := range texts {
		if whole := String(s); whole != near[i] {
			t.Errorf("%s: windows and whole text differ", cases()[i].name)
		}
	}
}

func BenchmarkString(b *testing.B) {
	line, _ := json.Marshal(map[string]string{"type": "assistant", "text": strings.Repeat("func main() { key := token[\"id\"]; fmt.Println(key, 42) }\n", 200)})
	for _, p := range [][]string{{"secrets"}, {"secrets", "gitleaks"}, Presets} {
		Configure(Options{Presets: p})
		b.Run(strings.Join(p, "+"), func(b *testing.B) {
			b.SetBytes(int64(len(line)))
			for b.Loop() {
				String(string(line))
			}
		})
	}
	Configure(Options{})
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
