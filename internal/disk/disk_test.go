package disk

import "testing"

func TestFree(t *testing.T) {
	n, err := Free(t.TempDir())
	if err != nil || n == 0 {
		t.Fatal(n, err)
	}
	if _, err := Free("/no/such/folder/anywhere"); err == nil {
		t.Fatal("a folder that isn't there has room")
	}
}

func TestWords(t *testing.T) {
	for n, want := range map[uint64]string{3 * GB: "3.0 GB", 12*GB + GB/2: "12.5 GB", 45 << 20: "45 MB", 0: "0 MB"} {
		if got := Words(n); got != want {
			t.Errorf("%d: %q, want %q", n, got, want)
		}
	}
}
