package ops

import "testing"

func TestCompactPreservesNumbers(t *testing.T) {
	if s := string(compact(`{ "id": 7213000000000000001, "n": 1.10 }`)); s != `{"id":7213000000000000001,"n":1.10}` {
		t.Fatal(s)
	}
}
