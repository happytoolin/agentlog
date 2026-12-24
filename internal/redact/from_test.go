package redact

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// whole runs the full pattern over the whole text, which is what From avoids.
func whole(s string) string {
	a := *active
	a.rules = slices.Clone(a.rules)
	for i := range a.rules {
		a.rules[i].at = nil
	}
	return a.apply(s, nil)
}

// pieces are what the patterns start with, what can stand before and in them, and near misses.
var pieces = []string{"sk-ant-", "sk-", "sk-proj-", "SK-", "ghp_", "gho_", "github_pat_", "AKIA", "akia", "ASIA", "AIza", "xoxb-1", "xoxp-", "sk_live_", "rk_live_", "k_live_",
	"npm_", "hf_", "eyJ", "eyJhbGciOi", ".eyJ", ".", "aws_secret_access_key", "AWS_SECRET_ACCESS_KEY=", "secretAccessKey", "Secret_Access_Key", "ſecret_access_key=", "ſecretAccessKey:", "awſ_ſecret_access_key=", "secret_acceſs_key=", "SECRET_ACCESS_KEY=", "secretacceſſKey=", `\":\"`, "Authorization: Bearer ", `"authorization":"bearer `,
	"AUTHORIZATION=", "Bearer ", " ", "\n", `\n`, `\t`, `\\n`, `\`, `"`, "'", ":", "=", "-", "_", "/", "+", "é", "\xff", "漢", "[REDACTED:jwt]",
	"-----BEGIN RSA PRIVATE KEY-----", "-----END RSA PRIVATE KEY-----"}

// word holds the characters that all kinds of tokens are made of.
var word = func() string {
	var b []byte
	for c := byte('0'); c <= 'z'; c++ {
		if c <= '9' || 'A' <= c && c <= 'Z' || c >= 'a' {
			b = append(b, c)
		}
	}
	return string(b)
}()

func randomText(r *rand.Rand) string {
	var b strings.Builder
	for range 1 + r.IntN(12) {
		if r.IntN(2) == 0 {
			b.WriteString(pieces[r.IntN(len(pieces))])
			continue
		}
		chars := word
		if r.IntN(3) == 0 {
			chars += "-_+/="
		}
		// The lengths at which the patterns start or stop to match, and others.
		for range []int{1, 9, 10, 16, 20, 32, 34, 35, 36, 40, 60, r.IntN(90)}[r.IntN(12)] {
			b.WriteByte(chars[r.IntN(len(chars))])
		}
	}
	return b.String()
}

func FuzzFromFindsTheSame(f *testing.F) {
	for i := range uint64(200) {
		f.Add(randomText(rand.New(rand.NewPCG(i, 1))))
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, want := String(s), whole(s); got != want {
			t.Fatalf("%q\n got %q\nwant %q", s, got, want)
		}
	})
}

func TestFromFindsTheSame(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	changed := 0
	for range 20_000 {
		s := randomText(r)
		got, want := String(s), whole(s)
		if got != want {
			t.Fatalf("%q\n got %q\nwant %q", s, got, want)
		}
		if got != s {
			changed++
		}
	}
	if changed < 2_000 {
		t.Fatalf("only %d texts held a secret", changed)
	}
}

// The comparison above uses the hints on both sides, so it cannot notice a name without one.
func TestNamesOfAWSSecrets(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for _, name := range []string{"aws_secret_access_key", "secret_access_key", "secretaccesskey"} {
		for range 2000 {
			var b strings.Builder
			for _, c := range name {
				forms := []string{string(c), strings.ToUpper(string(c))}
				switch c {
				case 's':
					forms = append(forms, "ſ")
				case 'k':
					forms = append(forms, "K")
				}
				b.WriteString(forms[r.IntN(len(forms))])
			}
			secret := strings.Repeat("Ab1/", 9) + "Ab12"
			if s := b.String() + "=" + secret; strings.Contains(String(s), secret) {
				t.Fatalf("not redacted: %s", s)
			}
		}
	}
}
