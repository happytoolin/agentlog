package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/s3sync"
	"golang.org/x/term"
)

const keysUsage = `usage: agentlog keys                show where the S3 keys come from
       agentlog keys set            type the keys in, test them, and store them in the system's keychain
       agentlog keys set --current  move the keys that are used now into the keychain
       agentlog keys set --file     store them in a file that only you can read, without a keychain
       agentlog keys remove         remove them from the keychain

Keys are never printed. For a password manager, set key_command in the config instead.

`

func cmdKeys(ctx context.Context, args []string) error {
	what := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		what, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("keys", flag.ExitOnError)
	current := fs.Bool("current", false, "with set: use the keys that agentlog finds now")
	file := fs.Bool("file", false, "with set: store them in a private file instead of the keychain")
	fs.Usage = func() { fmt.Fprint(os.Stderr, keysUsage); fs.PrintDefaults() }
	fs.Parse(args)
	return withConfig(func(c *config.Config) error {
		if c.S3.Bucket == "" {
			return errors.New("no bucket is set up: run agentlog init --s3 --s3-bucket <name> first")
		}
		switch what {
		case "":
			k, err := c.S3Keys()
			if err != nil {
				return err
			}
			fmt.Printf("bucket %s: keys from %s\n", c.S3.Bucket, k.From)
			if w := c.KeyWarning(); w != "" {
				fmt.Println("warning: " + w)
			}
			return nil
		case "set":
			return setKeys(ctx, c, *current, *file)
		case "remove":
			if err := c.ForgetKeys(); err != nil {
				return err
			}
			c.S3.Keychain = false
			fmt.Printf("removed the keys for bucket %s from the %s\n", c.S3.Bucket, config.KeychainName())
			return c.Save()
		}
		fs.Usage()
		return fmt.Errorf("unknown command keys %s", what)
	})
}

func setKeys(ctx context.Context, c *config.Config, current, file bool) error {
	var k config.Keys
	var err error
	if current {
		if k, err = c.S3Keys(); err == nil && (k.ID == "" || k.Token != "") {
			err = errors.New("there are no permanent keys to move")
		}
	} else {
		k, err = askKeys(c)
	}
	if err != nil {
		return err
	}
	test := *c
	test.S3.AccessKeyID, test.S3.SecretAccessKey = k.ID, k.Secret
	cl, err := s3sync.New(ctx, &test)
	if err == nil {
		err = cl.Check(ctx)
	}
	if err != nil {
		return fmt.Errorf("nothing stored, because the keys do not work: %w", err)
	}
	fmt.Printf("s3://%s/%s: list and write OK\n", c.S3.Bucket, c.S3.Prefix)

	old := ""
	if c.S3.EnvFile != "" {
		old = config.Expand(c.S3.EnvFile)
	}
	c.S3.AccessKeyID, c.S3.SecretAccessKey, c.S3.KeyCommand = "", "", ""
	where := "the " + config.KeychainName()
	if file {
		c.S3.Keychain, c.S3.EnvFile = false, filepath.Join(config.Dir(), "s3.env")
		where = config.Expand(c.S3.EnvFile)
		err = writeKeyFile(where, k)
	} else if c.S3.Keychain, c.S3.EnvFile = true, ""; true {
		// Never fall back to a file on its own: the user has to choose that.
		if err = c.StoreKeys(k); err != nil {
			err = fmt.Errorf("%w\nCheck the keychain before retrying, since a timed-out operation may still complete. On a machine without a keychain, use agentlog keys set --file", err)
		}
	}
	if err != nil {
		return err
	}
	if err := c.Save(); err != nil {
		return err
	}
	fmt.Println("stored the keys in " + where)
	fmt.Println("Explicitly configured keys take priority over environment credentials.")
	if old != "" && old != where && exists(old) {
		fmt.Printf("agentlog no longer reads %s. Delete it when nothing else needs it.\n", old)
	}
	return nil
}

func askKeys(c *config.Config) (config.Keys, error) {
	in := int(os.Stdin.Fd())
	if !term.IsTerminal(in) {
		return config.Keys{}, errors.New("this asks for keys, so run it yourself in a terminal: agentlog keys set")
	}
	fmt.Printf("Keys for bucket %s\n  Access key ID: ", c.S3.Bucket)
	id, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		return config.Keys{}, err
	}
	fmt.Print("  Secret access key (hidden): ")
	secret, err := term.ReadPassword(in)
	fmt.Println()
	if err != nil {
		return config.Keys{}, err
	}
	k := config.Keys{ID: strings.TrimSpace(id), Secret: strings.TrimSpace(string(secret))}
	if k.ID == "" || k.Secret == "" {
		return k, errors.New("both keys are needed")
	}
	return k, nil
}

func writeKeyFile(path string, k config.Keys) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".keys-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := fmt.Fprintf(f, "AGENTLOG_S3_ACCESS_KEY_ID=%s\nAGENTLOG_S3_SECRET_ACCESS_KEY=%s\n", k.ID, k.Secret); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
