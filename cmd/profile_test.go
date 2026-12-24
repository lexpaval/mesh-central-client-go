package cmd

import (
	"os"
	"testing"
)

// Piped secrets come one per line, the last may lack its newline.
func TestAskSecretPiped(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	stdin := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = stdin }()
	w.WriteString("pass word\r\n\nabc123")
	w.Close()
	for _, want := range []string{"pass word", "", "abc123", ""} {
		got, err := askSecret("Login key")
		if got != want || (err == nil) != (want != "") {
			t.Errorf("read %q, %v, want %q", got, err, want)
		}
	}
}
