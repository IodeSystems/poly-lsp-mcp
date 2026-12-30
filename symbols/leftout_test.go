package symbols

import "testing"

func TestIsLeftOut(t *testing.T) {
	lfs := []byte("version https://git-lfs.github.com/spec/v1\noid sha256:abc\nsize 123\n")
	cases := []struct {
		base    string
		content []byte
		want    bool
	}{
		{"app.min.js", nil, true},
		{"app.min.js", []byte("function F(){}\n"), true},
		{"app.min.css", nil, true},
		{"app.js", lfs, true},
		{"app.js", []byte("x\n"), false},
		{"app.js", nil, false},
		{".min.js", nil, false}, // hidden file, not *.min.*
		{"app.min", nil, false}, // no extension after .min
		{"minimal.js", nil, false},
		{"app.js", []byte(" version https://git-lfs.github.com/spec/v1\n"), false}, // prefix must be at start
		{"app.js", []byte{}, false},
		{"app.js", []byte("version https://git-lfs.github.com/spec/v1"), true},
	}
	for _, c := range cases {
		if got := IsLeftOut(c.base, c.content); got != c.want {
			t.Errorf("IsLeftOut(%q, %q) = %v, want %v", c.base, string(c.content), got, c.want)
		}
	}
}
