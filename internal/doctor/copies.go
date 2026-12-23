package doctor

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/s3sync"
	"github.com/happytoolin/agentlog/internal/store"
)

// CheckCopies verifies each expected backup against the local Parquet bytes.
// Do this explicitly since reading every object may incur egress charges.
func CheckCopies(ctx context.Context, c *config.Config) error {
	var cloud *s3sync.Client
	var err error
	if c.S3.Enabled {
		cloud, err = s3sync.New(ctx, c)
		if err != nil {
			return err
		}
	} else if len(c.Local.CopyTo) == 0 {
		return errors.New("no backup destinations configured")
	}
	root := c.StoreDir()
	n := 0
	err = filepath.WalkDir(root, func(p string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if e.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		parts := strings.Split(key, "/")
		if len(parts) != 4 || !strings.HasPrefix(parts[0], "agent=") || !strings.HasPrefix(parts[1], "machine=") || !strings.HasPrefix(parts[2], "month=") || !strings.HasSuffix(key, ".parquet") {
			return nil
		}
		own := store.IsOwn(strings.TrimPrefix(parts[1], "machine="), c.Machine)
		if len(c.Local.CopyTo) == 0 && !own {
			return nil
		}
		n++
		want, err := digest(os.OpenInRoot(root, rel))
		if err != nil {
			return err
		}
		for _, d := range c.Local.CopyTo {
			got, err := digest(os.OpenInRoot(config.Expand(d), rel))
			if err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("mirror mismatch in %s for %s", d, key)
			}
		}
		if cloud != nil && own {
			got, err := digest(cloud.OpenObject(ctx, key))
			if err != nil {
				return err
			}
			if got != want {
				return fmt.Errorf("cloud mismatch for %s", key)
			}
		}
		return nil
	})
	if err == nil && n == 0 {
		return errors.New("no local partitions to compare")
	}
	return err
}
func digest(f io.ReadCloser, err error) (string, error) {
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return string(h.Sum(nil)), err
}
