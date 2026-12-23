package config

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/shell"
	"github.com/zalando/go-keyring"
)

// Keys gives access to the bucket. Without an ID, the standard AWS credential chain is used.
type Keys struct {
	ID, Secret string
	Token      string // only with temporary keys
	From       string // where they were found, to show the user
}

const keychainService = "agentlog"

// keychainWait is short, because the system can ask the user something that nobody sees.
var keychainWait = 30 * time.Second

func (c *Config) keychainAccount() string {
	return "s3:" + strings.TrimSuffix(c.S3.Endpoint, "/") + "/" + c.S3.Bucket
}

// S3Keys finds the keys: in the config, the system keychain, key_command, env_file,
// then environment. A place that the config names but that has no keys is an
// error, so a sync never goes on with other keys than the user meant.
func (c *Config) S3Keys() (Keys, error) {
	if c.S3.AccessKeyID != "" && c.S3.SecretAccessKey != "" {
		return Keys{ID: c.S3.AccessKeyID, Secret: c.S3.SecretAccessKey, From: "the config file"}, nil
	}
	switch {
	case c.S3.Keychain:
		return c.keychainKeys()
	case c.S3.KeyCommand != "":
		return commandKeys(c.S3.KeyCommand)
	case c.S3.EnvFile != "":
		p := Expand(c.S3.EnvFile)
		f, err := os.Open(p)
		if err != nil {
			return Keys{}, err
		}
		defer f.Close()
		env, err := readEnv(f)
		if err != nil {
			return Keys{}, err
		}
		k := pick(func(n string) string { return env[n] })
		if k.Secret == "" {
			return k, fmt.Errorf("no keys in %s", p)
		}
		k.From = p
		return k, nil
	}
	if k := pick(os.Getenv); k.Secret != "" {
		k.From = "the environment"
		return k, nil
	}
	return Keys{From: "the AWS credential chain"}, nil
}

// pick takes a whole pair of one kind, never the ID of one and the secret of another.
func pick(get func(string) string) Keys {
	for _, p := range []string{"AGENTLOG_S3_", "R2_", "AWS_"} {
		if id, secret := get(p+"ACCESS_KEY_ID"), get(p+"SECRET_ACCESS_KEY"); id != "" && secret != "" {
			return Keys{ID: id, Secret: secret, Token: get(p + "SESSION_TOKEN")}
		}
	}
	return Keys{}
}

type storedKeys struct{ ID, Secret string }

func (c *Config) keychainKeys() (Keys, error) {
	var text string
	err := inTime(func() (err error) { text, err = keyring.Get(keychainService, c.keychainAccount()); return })
	if errors.Is(err, keyring.ErrNotFound) {
		return Keys{}, fmt.Errorf("the %s has no keys for bucket %s: run agentlog keys set", KeychainName(), c.S3.Bucket)
	}
	if err != nil {
		return Keys{}, keychainError(err)
	}
	var s storedKeys
	if json.Unmarshal([]byte(text), &s) != nil || s.ID == "" || s.Secret == "" {
		return Keys{}, fmt.Errorf("the entry in the %s is damaged: run agentlog keys set", KeychainName())
	}
	return Keys{ID: s.ID, Secret: s.Secret, From: "the " + KeychainName()}, nil
}

// StoreKeys puts keys in the system's keychain and reads them back.
func (c *Config) StoreKeys(k Keys) error {
	b, err := json.Marshal(storedKeys{k.ID, k.Secret})
	if err != nil {
		return err
	}
	if err := inTime(func() error { return keyring.Set(keychainService, c.keychainAccount(), string(b)) }); err != nil {
		return keychainError(err)
	}
	if got, err := c.keychainKeys(); err != nil {
		return err
	} else if got.ID != k.ID || got.Secret != k.Secret {
		return fmt.Errorf("the %s did not return the keys that were stored", KeychainName())
	}
	return nil
}

// ForgetKeys removes them from the system's keychain.
func (c *Config) ForgetKeys() error {
	err := inTime(func() error { return keyring.Delete(keychainService, c.keychainAccount()) })
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		return keychainError(err)
	}
	return nil
}

func keychainError(err error) error {
	hint := ""
	if runtime.GOOS == "darwin" {
		hint = ". Over SSH it is often locked: run security unlock-keychain first"
	}
	return fmt.Errorf("cannot use the %s: %w%s", KeychainName(), err, hint)
}

// KeychainName is what this system calls its store for secrets.
func KeychainName() string {
	switch runtime.GOOS {
	case "darwin":
		return "macOS Keychain"
	case "windows":
		return "Windows Credential Manager"
	}
	return "system keyring (Secret Service)"
}

func inTime(fn func() error) error {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(keychainWait):
		return fmt.Errorf("no answer after %s", keychainWait)
	}
}

// commandKeys runs key_command. It prints the JSON of AWS's credential_process, or
// KEY=VALUE lines like an env_file. Errors never hold its output, which can be a secret.
func commandKeys(line string) (Keys, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	cmd := shell.Command(ctx, line)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return Keys{}, errors.New("key_command gave no answer in a minute")
	}
	if err != nil {
		return Keys{}, fmt.Errorf("key_command failed (run it by hand to see why): %s", cmd.ProcessState)
	}
	var k Keys
	if out = bytes.TrimSpace(out); bytes.HasPrefix(out, []byte("{")) {
		var j struct{ AccessKeyId, SecretAccessKey, SessionToken string }
		if json.Unmarshal(out, &j) == nil {
			k = Keys{ID: j.AccessKeyId, Secret: j.SecretAccessKey, Token: j.SessionToken}
		}
	} else if env, err := readEnv(bytes.NewReader(out)); err == nil {
		k = pick(func(n string) string { return env[n] })
	}
	if k.ID == "" || k.Secret == "" {
		return Keys{}, errors.New("key_command printed no keys: it has to print AGENTLOG_S3_ACCESS_KEY_ID=… and AGENTLOG_S3_SECRET_ACCESS_KEY=… lines, or the JSON of AWS's credential_process")
	}
	k.From = "key_command"
	return k, nil
}

// KeyWarning says when other users of this machine can read a file that holds keys.
func (c *Config) KeyWarning() string {
	p := ""
	switch {
	case c.S3.SecretAccessKey != "":
		p = Path()
	case c.S3.EnvFile != "" && !c.S3.Keychain && c.S3.KeyCommand == "":
		p = Expand(c.S3.EnvFile)
	}
	if fi, err := os.Stat(p); p == "" || err != nil || runtime.GOOS == "windows" || fi.Mode().Perm()&0o077 == 0 {
		return ""
	}
	return fmt.Sprintf("other users of this machine can read the keys in %s: run chmod 600 on it", p)
}

// readEnv reads KEY=VALUE lines. Quotes around values are removed.
func readEnv(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			out[strings.TrimSpace(strings.TrimPrefix(k, "export "))] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return out, sc.Err()
}
