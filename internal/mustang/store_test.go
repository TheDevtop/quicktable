package mustang

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

func newTestStore(t testing.TB) *Store {
	t.Helper()
	s, err := Open(badger.DefaultOptions("").WithInMemory(true).WithLogger(nil))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestBatchAndQuery(t *testing.T) {
	s := newTestStore(t)
	err := s.Batch().
		Set("items", "a1", "price", 2.5).
		Set("items", "a1", "stock", true).
		Set("items", "a2", "price", 7.0).
		Set("items", "a2", "stock", false).
		Set("items", "a3", "price", 4.0).
		Set("items", "a3", "stock", true).
		Set("items", "b1", "stock", true).
		Commit()
	if err != nil {
		t.Fatal(err)
	}

	// Filter on a column that the projection omits. Apply the limit after filtering.
	q := s.Query("items").Prefix("a").Where("stock", Eq, true).Select("price").Reverse().Limit(2)
	rows, err := q.Run()
	if err != nil {
		t.Fatal(err)
	}
	want := []Result{{"a3", Row{"price": 4.0}}, {"a1", Row{"price": 2.5}}}
	if !reflect.DeepEqual(rows, want) {
		t.Fatalf("Run: got %v, want %v", rows, want)
	}

	keys, err := q.Keys()
	if err != nil || !reflect.DeepEqual(keys, []string{"a3", "a1"}) {
		t.Fatalf("Keys: got %v, %v", keys, err)
	}
}

func TestFailedConditionRollsBackEarlierWrites(t *testing.T) {
	s := newTestStore(t)
	if err := s.Batch().Set("items", "a", "count", 5.0).Commit(); err != nil {
		t.Fatal(err)
	}
	err := s.Batch().
		Incr("items", "a", "count", 1).
		Set("items", "b", "name", "tea").
		If("items", "a", "count", Gt, 10.0).
		Commit()
	if !errors.Is(err, ErrCondition) {
		t.Fatalf("got %v, want ErrCondition", err)
	}
	values, err := s.GetValues([]Cell{{"items", "b", "name"}, {"items", "a", "count"}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []Value{nil, 5.0}; !reflect.DeepEqual(values, want) {
		t.Fatalf("GetValues: got %v, want %v", values, want)
	}
}

func BenchmarkReads(b *testing.B) {
	s := newTestStore(b)
	batch := s.Batch()
	for i := 0; i < 1000; i++ {
		row := fmt.Sprintf("item%03d", i)
		batch.Set("items", row, "price", float64(i)).Set("items", row, "stock", i%2 == 0)
	}
	if err := batch.Commit(); err != nil {
		b.Fatal(err)
	}

	b.Run("GetValue", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			v, err := s.GetValue("items", "item500", "price")
			if err != nil || v != 500.0 {
				b.Fatalf("GetValue: got %v, %v", v, err)
			}
		}
	})
	b.Run("FilteredProjection", func(b *testing.B) {
		q := s.Query("items").Prefix("item5").Where("stock", Eq, true).Select("price")
		b.ReportAllocs()
		for b.Loop() {
			rows, err := q.Run()
			if err != nil || len(rows) != 50 {
				b.Fatalf("Run: got %d rows, %v", len(rows), err)
			}
		}
	})
}
