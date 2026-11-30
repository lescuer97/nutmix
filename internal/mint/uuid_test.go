package mint

import (
	"bytes"
	"testing"
	"time"
)

func TestNewQuoteUUIDFrom(t *testing.T) {
	entropy := []byte{0, 1, 2, 3, 4, 5, 0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd}
	now := time.UnixMilli(0x123456789abc)
	id, err := newQuoteUUIDFrom(now, bytes.NewReader(entropy))
	if err != nil {
		t.Fatal(err)
	}
	const want = "12345678-9abc-7bcd-af01-23456789abcd"
	if id.String() != want {
		t.Fatalf("UUID = %s, want %s", id, want)
	}
	if _, err := newQuoteUUIDFrom(now, bytes.NewReader(nil)); err == nil {
		t.Fatal("expected entropy read error")
	}
}
