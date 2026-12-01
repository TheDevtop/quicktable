package mustang

/*
	The Mustang wide-column engine,
	optimized for read and query performance.

	Writes go through Batch; Store only reads.
*/

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/dgraph-io/badger/v4"
)

// Value holds a string, bool or float64.
type Value any

// Row maps column names to values; Table maps rowKeys to rows.
type (
	Row   map[string]Value // column -> value
	Table map[string]Row   // rowKey -> row
)

const sep byte = 0x00

// Value tags; stored as the first byte of every encoded value.
const (
	tagString byte = iota + 1
	tagBool
	tagNumber
)

// Errors returned by the engine; test for them with errors.Is.
var (
	ErrNotFound = errors.New("mustang: not found")
	ErrName     = errors.New("mustang: invalid name")
	ErrType     = errors.New("mustang: unsupported value type")
	ErrCorrupt  = errors.New("mustang: corrupt value")
)

// checkName rejects empty names and names with whitespace or the key separator.
func checkName(s string) error {
	if len(s) == 0 {
		return fmt.Errorf("%w: empty", ErrName)
	}
	if strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || r == rune(sep) }) >= 0 {
		return fmt.Errorf("%w: %q", ErrName, s)
	}
	return nil
}

// checkBound rejects a key bound holding the key separator. Bounds
// need not be names, but a separator would let one fall inside the
// cells of a row, so a scan could start or end within that row.
func checkBound(s string) error {
	if strings.IndexByte(s, sep) >= 0 {
		return fmt.Errorf("%w: %q", ErrName, s)
	}
	return nil
}

// checkNames runs checkName on each name and returns the first error.
func checkNames(names ...string) error {
	for _, n := range names {
		if err := checkName(n); err != nil {
			return err
		}
	}
	return nil
}

// key joins names with sep. A trailing sep is added when fewer
// than three names are given, so the result is a prefix that
// cannot match a longer sibling name (e.g. "users" vs "users2").
func key(names ...string) []byte {
	var buf bytes.Buffer
	for i, n := range names {
		if i > 0 {
			buf.WriteByte(sep)
		}
		buf.WriteString(n)
	}
	if len(names) < 3 {
		buf.WriteByte(sep)
	}
	return buf.Bytes()
}

// path renders a key as table/row/col for error messages.
func path(k []byte) string {
	return string(bytes.ReplaceAll(bytes.TrimSuffix(k, []byte{sep}), []byte{sep}, []byte("/")))
}

// Name levels within a cell key.
const (
	lvlTable = iota
	lvlRow
	lvlCol
)

// field returns the name at level lvl of a cell key without allocating.
func field(k []byte, lvl int) []byte {
	for ; lvl > 0; lvl-- {
		i := bytes.IndexByte(k, sep)
		if i < 0 {
			return nil
		}
		k = k[i+1:]
	}
	if i := bytes.IndexByte(k, sep); i >= 0 {
		return k[:i]
	}
	return k
}

// encode tags v and lays it out so that, for values of one type,
// bytes.Compare on the encodings orders them like the values.
// Conditions and Min/Max therefore work on raw cells without decoding.
func encode(v Value) ([]byte, error) {
	switch v := v.(type) {
	case string:
		return append([]byte{tagString}, v...), nil
	case bool:
		if v {
			return []byte{tagBool, 1}, nil
		}
		return []byte{tagBool, 0}, nil
	case float64:
		if math.IsNaN(v) {
			return nil, fmt.Errorf("%w: NaN", ErrType)
		}
		if v == 0 {
			v = 0 // -0 == 0, so store both alike
		}
		bits := math.Float64bits(v)
		if bits>>63 == 1 {
			bits = ^bits
		} else {
			bits |= 1 << 63
		}
		buf := make([]byte, 9)
		buf[0] = tagNumber
		binary.BigEndian.PutUint64(buf[1:], bits)
		return buf, nil
	}
	return nil, fmt.Errorf("%w: %T", ErrType, v)
}

// decode reverses encode. It rejects unknown tags and payloads of the
// wrong length, which only a damaged or foreign database holds.
func decode(b []byte) (Value, error) {
	if len(b) == 0 {
		return nil, ErrCorrupt
	}
	tag, p := b[0], b[1:]
	switch tag {
	case tagString:
		return string(p), nil
	case tagBool:
		if len(p) != 1 {
			return nil, ErrCorrupt
		}
		return p[0] == 1, nil
	case tagNumber:
		if len(p) != 8 {
			return nil, ErrCorrupt
		}
		bits := binary.BigEndian.Uint64(p)
		if bits>>63 == 1 {
			bits &^= 1 << 63
		} else {
			bits = ^bits
		}
		return math.Float64frombits(bits), nil
	}
	return nil, fmt.Errorf("%w: tag %d", ErrCorrupt, tag)
}

// cell is an encoded value kept by a scan.
type cell struct {
	col, val []byte
}

// decodeRow decodes the cells kept by a scan into a Row.
func decodeRow(cells []cell) (Row, error) {
	row := make(Row, len(cells))
	for _, c := range cells {
		v, err := decode(c.val)
		if err != nil {
			return nil, err
		}
		row[string(c.col)] = v
	}
	return row, nil
}

// Store is a Mustang database on top of Badger. It is safe for
// concurrent use; writes go through Batch or Incr.
type Store struct {
	db *badger.DB
}

// Open opens, or creates, the Badger database described by opt.
func Open(opt badger.Options) (*Store, error) {
	db, err := badger.Open(opt)
	if err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the database; s must not be used afterwards.
func (s *Store) Close() error {
	return s.db.Close()
}

// iter calls fn for every item under prefix. Values are prefetched
// only when the caller reads most of them.
func iter(txn *badger.Txn, prefix []byte, vals bool, fn func(it *badger.Iterator) error) error {
	opt := badger.DefaultIteratorOptions
	opt.PrefetchValues = vals
	opt.Prefix = prefix
	it := txn.NewIterator(opt)
	defer it.Close()
	for it.Rewind(); it.Valid(); it.Next() {
		if err := fn(it); err != nil {
			return err
		}
	}
	return nil
}

// names lists distinct names at level lvl under prefix. After each name
// it seeks past every key sharing it: one seek per name, not per cell.
func (s *Store) names(prefix []byte, lvl int) ([]string, error) {
	var out []string
	err := s.db.View(func(txn *badger.Txn) error {
		opt := badger.DefaultIteratorOptions
		opt.PrefetchValues = false
		opt.Prefix = prefix
		it := txn.NewIterator(opt)
		defer it.Close()
		next := append([]byte{}, prefix...)
		for it.Rewind(); it.Valid(); {
			n := field(it.Item().Key(), lvl)
			out = append(out, string(n))
			next = append(append(next[:len(prefix)], n...), sep+1)
			it.Seek(next)
		}
		return nil
	})
	return out, err
}

// ScanTables lists the table names in key order.
func (s *Store) ScanTables() ([]string, error) {
	return s.names(nil, lvlTable)
}

// GetTable reads every row of table t. A table exists only while it
// has cells, so an empty one is ErrNotFound.
func (s *Store) GetTable(t string) (Table, error) {
	tab := Table{}
	err := s.Query(t).scan(nil, func(k []byte, cells []cell) error {
		row, err := decodeRow(cells)
		if err != nil {
			return err
		}
		tab[string(k)] = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(tab) == 0 {
		return nil, ErrNotFound
	}
	return tab, nil
}

// ScanRows lists the rowKeys of table t in key order.
func (s *Store) ScanRows(t string) ([]string, error) {
	if err := checkName(t); err != nil {
		return nil, err
	}
	return s.names(key(t), lvlRow)
}

// GetRow reads every cell of row r in table t, or returns ErrNotFound
// when it has none.
func (s *Store) GetRow(t, r string) (Row, error) {
	if err := checkNames(t, r); err != nil {
		return nil, err
	}
	row := Row{}
	err := s.db.View(func(txn *badger.Txn) error {
		return iter(txn, key(t, r), true, func(it *badger.Iterator) error {
			return it.Item().Value(func(b []byte) error {
				v, err := decode(b)
				if err != nil {
					return err
				}
				row[string(field(it.Item().Key(), lvlCol))] = v
				return nil
			})
		})
	})
	if err != nil {
		return nil, err
	}
	if len(row) == 0 {
		return nil, ErrNotFound
	}
	return row, nil
}

// ScanColumns lists the column names of table t in order of first
// appearance. It walks every key of the table, as there is no column index.
func (s *Store) ScanColumns(t string) ([]string, error) {
	if err := checkName(t); err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	err := s.db.View(func(txn *badger.Txn) error {
		return iter(txn, key(t), false, func(it *badger.Iterator) error {
			c := field(it.Item().Key(), lvlCol)
			if !seen[string(c)] {
				seen[string(c)] = true
				out = append(out, string(c))
			}
			return nil
		})
	})
	return out, err
}

// GetColumn returns rowKey -> value for the rows of table t that have
// column c, or ErrNotFound when none does.
func (s *Store) GetColumn(t, c string) (map[string]Value, error) {
	out := map[string]Value{}
	err := s.Query(t).fold(c, func(k, b []byte) error {
		v, err := decode(b)
		if err != nil {
			return err
		}
		out[string(k)] = v
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrNotFound
	}
	return out, nil
}

// GetValue reads cell t/r/c, or returns ErrNotFound when it is absent.
func (s *Store) GetValue(t, r, c string) (Value, error) {
	vs, err := s.GetValues([]Cell{{t, r, c}})
	if err != nil {
		return nil, err
	}
	if vs[0] == nil {
		return nil, ErrNotFound
	}
	return vs[0], nil
}
