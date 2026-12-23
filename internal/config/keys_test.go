package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func clearKeyEnv(t *testing.T) {
	for _, p := range []string{"AGENTLOG_S3_", "R2_", "AWS_"} {
		for _, n := range []string{"ACCESS_KEY_ID", "SECRET_ACCESS_KEY", "SESSION_TOKEN"} {
			t.Setenv(p+n, "")
		}
	}
}

func TestKeychain(t *testing.T) {
	clearKeyEnv(t)
	keyring.MockInit()
	c := &Config{S3: S3{Bucket: "b", Keychain: true, EnvFile: "/does/not/exist"}}
	if _, err := c.S3Keys(); err == nil || !strings.Contains(err.Error(), "agentlog keys set") {
		t.Errorf("no keys stored: %v", err)
	}
	if err := c.StoreKeys(Keys{ID: "id", Secret: `s"e'c$ret`}); err != nil {
		t.Fatal(err)
	}
	if k, err := c.S3Keys(); err != nil || k.ID != "id" || k.Secret != `s"e'c$ret` {
		t.Errorf("got %+v, %v", k, err)
	}
	if err := c.ForgetKeys(); err != nil {
		t.Error(err)
	}
	if err := c.ForgetKeys(); err != nil {
		t.Error("removing nothing:", err)
	}
	keyring.MockInitWithError(errors.New("locked"))
	if err := c.StoreKeys(Keys{ID: "id", Secret: "x"}); err == nil {
		t.Error("a locked keychain has to be an error")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "other") // half a pair is no pair
	t.Setenv("R2_SECRET_ACCESS_KEY", "other")
	if _, err := c.S3Keys(); err == nil {
		t.Error("mixed two pairs")
	}
}

func TestKeyCommandAndFile(t *testing.T) {
	clearKeyEnv(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "keys")
	show := "cat " + file
	if runtime.GOOS == "windows" {
		show = "type " + file
	}
	for text, want := range map[string]string{
		"AGENTLOG_S3_ACCESS_KEY_ID=a\nAGENTLOG_S3_SECRET_ACCESS_KEY='b'\n":                "a b ",
		`{"Version": 1, "AccessKeyId": "a", "SecretAccessKey": "b", "SessionToken": "c"}`: "a b c",
		"hunter2": "",
	} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		k, err := (&Config{S3: S3{KeyCommand: show}}).S3Keys()
		if want == "" {
			if err == nil || strings.Contains(err.Error(), "hunter2") {
				t.Errorf("bad output: %v", err)
			}
		} else if got := k.ID + " " + k.Secret + " " + k.Token; err != nil || got != want {
			t.Errorf("%s: got %q, %v", text, got, err)
		}
	}
	if _, err := (&Config{S3: S3{KeyCommand: "exit 3"}}).S3Keys(); err == nil {
		t.Error("a failing command has to be an error")
	}

	os.WriteFile(file, []byte("R2_ACCESS_KEY_ID=a\nR2_SECRET_ACCESS_KEY=b\n"), 0o600)
	c := &Config{S3: S3{EnvFile: file}}
	if k, err := c.S3Keys(); err != nil || k.ID != "a" || k.Secret != "b" {
		t.Errorf("env_file: %v", err)
	}
	if runtime.GOOS != "windows" {
		if w := c.KeyWarning(); w != "" {
			t.Error("private file:", w)
		}
		os.Chmod(file, 0o644)
		if c.KeyWarning() == "" {
			t.Error("no warning about a file that others can read")
		}
	}
}

func TestKeychainOverridesAmbientCredentials(t *testing.T) {
	clearKeyEnv(t)
	keyring.MockInit()
	c := &Config{S3: S3{Keychain: true, Bucket: "example", Endpoint: "https://one.example"}}
	if err := c.StoreKeys(Keys{ID: "chosen", Secret: "synthetic"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "ambient")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
	if k, err := c.S3Keys(); err != nil || k.ID != "chosen" {
		t.Fatal("configured credential was ignored")
	}
	c.S3.Endpoint = "https://two.example"
	if _, err := c.S3Keys(); err == nil {
		t.Fatal("reused credentials for a different endpoint")
	}
}
