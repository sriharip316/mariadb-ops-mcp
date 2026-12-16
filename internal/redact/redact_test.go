package redact

import (
	"strings"
	"testing"
)

func TestRedactSQL(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "strings and numbers",
			in:   "SELECT * FROM orders WHERE user_id = 42 AND email = 'alice@example.com' AND note = \"O''Brien \\\"hi\\\"\" LIMIT 10",
			want: "SELECT * FROM orders WHERE user_id = ? AND email = ? AND note = ? LIMIT ?",
		},
		{
			name: "preserves identifiers with digits",
			in:   "SELECT c1, utf8mb4_col2 FROM `table_2026` WHERE id IN (1, 2.5, 0xdeadbeef, 1.5e-3)",
			want: "SELECT c1, utf8mb4_col2 FROM `table_2026` WHERE id IN (?, ?, ?, ?)",
		},
		{
			name: "collapses newlines and spaces",
			in:   "  SELECT  a\n  FROM\t\tt1  WHERE  x = 99 ",
			want: "SELECT a FROM t1 WHERE x = ?",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSQL(tc.in, 300)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRedactSQLTruncation(t *testing.T) {
	in := "SELECT " + strings.Repeat("col, ", 100) + "id FROM orders WHERE x = 1"
	got := RedactSQL(in, 40)
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", got)
	}
	if len([]rune(got)) != 43 {
		t.Fatalf("expected 40 chars + '...', got %d runes", len([]rune(got)))
	}
}

func TestRedactBlock(t *testing.T) {
	in := "RECORD LOCKS\nTRX ID 12345\nUPDATE accounts SET secret = 'token-abc' WHERE id = 99\n"
	got := RedactBlock(in, 4096)
	if strings.Contains(got, "token-abc") || strings.Contains(got, "12345") || strings.Contains(got, "99") {
		t.Fatalf("expected literals redacted, got %q", got)
	}
	if !strings.Contains(got, "\n") {
		t.Fatalf("expected newlines preserved, got %q", got)
	}

	// Multi-byte UTF-8 truncation boundary check for RedactBlock
	utf8Block := strings.Repeat("é", 30)
	trunc := RedactBlock(utf8Block, 15)
	if len(trunc) > 15 {
		t.Fatalf("expected RedactBlock max 15 bytes, got %d (%q)", len(trunc), trunc)
	}
	if got := RedactBlock("short", 100); got != "short" {
		t.Fatalf("expected short unchanged, got %q", got)
	}
	if got := RedactSQL("SELECT 1", 0); got != "SELECT ?" {
		t.Fatalf("expected no truncation when maxChars <= 0, got %q", got)
	}
}
