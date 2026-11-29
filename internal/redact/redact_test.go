package redact

import (
	"strings"
	"testing"
)

func TestText(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"password=hunter2hunter2", "password=[redacted]"},
		{`{"password": "s3cr3t value"}`, `{"password": [redacted]}`},
		{"Password:  hunter2 rest", "Password:  [redacted] rest"},
		{"pw=abc&x=1", "pw=[redacted]&x=1"},
		// The host's banner says something about the password without
		// showing it: kept as it is.
		{"  Password:  (fixed password; not shown)", "  Password:  (fixed password; not shown)"},
		// A bracket with no space in it may be a password.
		{"password=(abc123", "password=[redacted]"},
		{"https://h/abcdefghijklmnop/x", "https://h/[token]/x"},
	} {
		if got := Text(c.in); got != c.want {
			t.Errorf("Text(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// Reports are redacted where their parts are made and again as a whole:
// a second pass changes nothing.
func TestTextTwice(t *testing.T) {
	in := strings.Join([]string{
		"password=hunter2hunter2",
		"  Password:  (fixed password; not shown)",
		`token: "abc def"`,
		"pass=xyz;",
		"x " + strings.Repeat("A", 40),
	}, "\n")
	once := Text(in)
	for i := 0; i < 3; i++ {
		if again := Text(once); again != once {
			t.Fatalf("pass %d changed the text:\n%s\nto\n%s", i+2, once, again)
		}
	}
	if strings.Contains(once, "hunter2") || strings.Contains(once, "xyz") || strings.Contains(once, "abc def") {
		t.Fatalf("a secret is left: %s", once)
	}
}
