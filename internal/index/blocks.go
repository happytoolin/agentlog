package index

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"hash/maphash"
	"sync"

	"github.com/klauspost/compress/zstd"
	"modernc.org/sqlite"
)

// The texts are most of the index. They are stored in compressed blocks of several texts,
// which takes about a quarter of the space. The view texts shows them one by one, and FTS5
// reads them through it when it makes a snippet.

// blockBytes is the size from which a block is full. Reading one text decompresses its block.
// Larger blocks compress better; 512 KiB keeps the cache below 8 MiB and a read under a
// millisecond.
const blockBytes = 512 << 10

// blockCache keeps the last blocks read, because texts that are read together are mostly in
// the same block. The key is a hash of the compressed block, so it works for any index.
var blockCache = struct {
	sync.Mutex
	seed   maphash.Seed
	blocks map[uint64][]byte
	order  []uint64
}{seed: maphash.MakeSeed(), blocks: map[uint64][]byte{}}

const cachedBlocks = 16

var unzip = func() *zstd.Decoder {
	d, err := zstd.NewReader(nil)
	if err != nil {
		panic(err)
	}
	return d
}()

func init() {
	// piece(block, at, len) is one text of a compressed block.
	sqlite.MustRegisterDeterministicScalarFunction("piece", 3, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		data, ok := args[0].([]byte)
		at, ok1 := args[1].(int64)
		n, ok2 := args[2].(int64)
		if !ok || !ok1 || !ok2 {
			return nil, nil
		}
		b, err := unpackBlock(data)
		if err != nil {
			return nil, fmt.Errorf("index block: %w", err)
		}
		if at < 0 || n < 0 || at+n > int64(len(b)) {
			return nil, fmt.Errorf("index block: no text at %d", at)
		}
		return string(b[at : at+n]), nil
	})
}

// unpackBlock decompresses a block. The result is shared: do not change it.
func unpackBlock(data []byte) ([]byte, error) {
	c := &blockCache
	k := maphash.Bytes(c.seed, data)
	c.Lock()
	b, ok := c.blocks[k]
	c.Unlock()
	if ok {
		return b, nil
	}
	b, err := unzip.DecodeAll(data, nil)
	if err != nil {
		return nil, err
	}
	c.Lock()
	defer c.Unlock()
	if _, ok := c.blocks[k]; !ok {
		if len(c.order) >= cachedBlocks {
			delete(c.blocks, c.order[0])
			c.order = c.order[1:]
		}
		c.blocks[k], c.order = b, append(c.order, k)
	}
	return b, nil
}

var zip = func() *zstd.Encoder {
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithEncoderCRC(false), zstd.WithWindowSize(1<<20))
	if err != nil {
		panic(err)
	}
	return e
}()

type packed struct {
	id   int64
	data []byte
}

// blockWriter collects new texts into blocks. Blocks are compressed in the background and
// written by the goroutine that adds the texts.
type blockWriter struct {
	ins     *sql.Stmt // of the current transaction
	next    int64     // id of the block that is being filled
	buf     []byte
	done    chan packed
	pending int
}

// packers is how many blocks are compressed at once.
const packers = 4

func newBlockWriter(db *sql.DB) (*blockWriter, error) {
	b := &blockWriter{done: make(chan packed, packers)}
	err := db.QueryRow("SELECT coalesce(max(id), 0) + 1 FROM blocks").Scan(&b.next)
	return b, err
}

// add puts a text into the block with the id next, where it starts at the returned offset.
func (b *blockWriter) add(text string) (at int) {
	at = len(b.buf)
	b.buf = append(b.buf, text...)
	return at
}

// flush starts to compress the current block if it is full, or in any case with all set.
// With all, it also waits until every block is written.
func (b *blockWriter) flush(all bool) error {
	if len(b.buf) >= blockBytes || all && len(b.buf) > 0 {
		if b.pending == packers {
			if err := b.write(); err != nil {
				return err
			}
		}
		id, buf := b.next, b.buf
		b.next, b.buf = b.next+1, make([]byte, 0, blockBytes+messageChars)
		b.pending++
		go func() { b.done <- packed{id, zip.EncodeAll(buf, nil)} }()
	}
	for all && b.pending > 0 {
		if err := b.write(); err != nil {
			return err
		}
	}
	return nil
}

func (b *blockWriter) write() error {
	p := <-b.done
	b.pending--
	_, err := b.ins.Exec(p.id, p.data)
	return err
}

// dropTexts removes the texts that no doc points to any more, also from their blocks, so
// that nothing of a deleted session stays in the index.
func dropTexts(tx *sql.Tx) error {
	const orphans = ` WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.text_id = bodies.id)`
	if _, err := tx.Exec(`INSERT INTO fts(fts, rowid, body) SELECT 'delete', texts.id, texts.body FROM texts
		WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.text_id = texts.id)`); err != nil {
		return err
	}
	blocks, err := ints(tx, "SELECT DISTINCT block FROM bodies"+orphans)
	if err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM bodies" + orphans); err != nil {
		return err
	}
	for _, id := range blocks {
		if err := shrinkBlock(tx, id); err != nil {
			return fmt.Errorf("block %d: %w", id, err)
		}
	}
	return nil
}

// shrinkBlock writes a block again with only the texts that are still there.
func shrinkBlock(tx *sql.Tx, id int64) error {
	left, err := ints(tx, "SELECT id FROM bodies WHERE block = ? ORDER BY at", id)
	if err != nil {
		return err
	}
	if len(left) == 0 {
		_, err := tx.Exec("DELETE FROM blocks WHERE id = ?", id)
		return err
	}
	var data []byte
	if err := tx.QueryRow("SELECT data FROM blocks WHERE id = ?", id).Scan(&data); err != nil {
		return err
	}
	old, err := unzip.DecodeAll(data, nil)
	if err != nil {
		return err
	}
	var buf []byte
	for _, t := range left {
		var at, n int
		if err := tx.QueryRow("SELECT at, len FROM bodies WHERE id = ?", t).Scan(&at, &n); err != nil {
			return err
		}
		if at < 0 || n < 0 || at+n > len(old) {
			return fmt.Errorf("no text at %d", at)
		}
		if _, err := tx.Exec("UPDATE bodies SET at = ? WHERE id = ?", len(buf), t); err != nil {
			return err
		}
		buf = append(buf, old[at:at+n]...)
	}
	_, err = tx.Exec("UPDATE blocks SET data = ? WHERE id = ?", zip.EncodeAll(buf, nil), id)
	return err
}

func ints(tx *sql.Tx, q string, args ...any) ([]int64, error) {
	rows, err := tx.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var n int64
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}
