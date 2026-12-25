package session

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestRecoverUnterminatedEntryAndAppend(t *testing.T) {
	for _, tail := range []string{"", `{"type":"mess`, "{broken\n", "{broken"} {
		s, err := NewFileStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		h, err := s.Create(Header{ID: "recover"})
		if err != nil {
			t.Fatal(err)
		}
		e := Entry{Type: EntryTypeMessage, Message: &Message{Role: RoleUser}}
		if _, err = s.Append(h.ID, e); err != nil {
			t.Fatal(err)
		}
		path := s.path(h.ID)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if tail == "" {
			data = bytes.TrimSuffix(data, []byte("\n"))
		} else {
			data = append(data, tail...)
		}
		if err = os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		tr, err := s.Get(h.ID)
		if strings.HasPrefix(tail, "{broken") {
			if err == nil {
				t.Fatal("corruption hidden")
			}
			continue
		}
		if err != nil || len(tr.Entries) != 1 {
			t.Fatal(tr, err)
		}
		if _, err = s.Append(h.ID, e); err != nil {
			t.Fatal(err)
		}
		tr, err = s.Get(h.ID)
		if err != nil || len(tr.Entries) != 2 {
			t.Fatal(tr, err)
		}
	}
}
func TestLargeHeaderRoundTrip(t *testing.T) {
	s, err := NewFileStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	title := strings.Repeat("a", 16<<20)
	h, err := s.Create(Header{ID: "large", Title: title})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = readFileHeaderVersion(s.path(h.ID)); err != nil {
		t.Fatal(err)
	}
	tr, err := s.Get(h.ID)
	if err != nil || tr.Header.Title != title {
		t.Fatal("large header", err)
	}
}
