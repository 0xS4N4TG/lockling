package fp

import "testing"

func TestMovingSeesPathsAboveAndBelow(t *testing.T) {
	for held, want := range map[string]bool{
		"Not Encrypted":     true,
		"Not Encrypted/a/b": true,
		"Not Encrypted 2":   false,
		"other/x":           false,
	} {
		tr := &Tree{hold: map[string]int{held: 1}}
		if got := tr.Moving("Not Encrypted"); got != want {
			t.Errorf("%q held: got %v, want %v", held, got, want)
		}
	}
}
