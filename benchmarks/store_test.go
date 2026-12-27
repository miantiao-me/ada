package benchmarks

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	ada "github.com/miantiao-me/ada/src"
)

func BenchmarkSessionHistory(b *testing.B) {
	for _, size := range []int{10, 100, 1000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			dir := b.TempDir()
			store, err := ada.OpenStore(filepath.Join(dir, "history.db"))
			if err != nil {
				b.Fatal(err)
			}
			defer store.Close()
			session, err := store.NewSession(dir)
			if err != nil {
				b.Fatal(err)
			}
			for range size {
				if _, err := store.Append(context.Background(), session.ID, "user", map[string]string{"text": "hello"}, 0, 0, false); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			for b.Loop() {
				path, err := store.Events(session.ID, true)
				if err != nil || len(path) != size {
					b.Fatal(len(path), err)
				}
			}
		})
	}
}
