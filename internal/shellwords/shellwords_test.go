package shellwords

import (
	"reflect"
	"strings"
	"testing"
)

func TestSplit(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"ax ssh task", []string{"ax", "ssh", "task"}},
		{"  ax \t ssh\n", []string{"ax", "ssh"}},
		{`/usr/bin/ax -a default --server http://127.0.0.1:18080 ssh t1 -- sh -lc 'cd /workspace && ls | wc -l'`,
			[]string{"/usr/bin/ax", "-a", "default", "--server", "http://127.0.0.1:18080", "ssh", "t1", "--", "sh", "-lc", "cd /workspace && ls | wc -l"}},
		{`ax 'it'\''s'`, []string{"ax", "it's"}},
		{`ax "a b" c`, []string{"ax", "a b", "c"}},
		{`ax "say \"hi\" \\ there"`, []string{"ax", `say "hi" \ there`}},
		{`ax a\ b`, []string{"ax", "a b"}},
		{`ax ''`, []string{"ax", ""}},
		{`ax 'keeps $HOME and ` + "`x`" + `'`, []string{"ax", "keeps $HOME and `x`"}},
		{"ax pre'mid'\"post\"", []string{"ax", "premidpost"}},
	}
	for _, tt := range tests {
		got, err := Split(tt.in)
		if err != nil {
			t.Errorf("Split(%q): %v", tt.in, err)
			continue
		}
		if !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Split(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSplitRefuses(t *testing.T) {
	tests := []struct{ in, wantErr string }{
		{"", "empty"},
		{"   ", "empty"},
		{"ax 'open", "single quote"},
		{`ax "open`, "double quote"},
		{"ax ssh t; rm -rf /", `";"`},
		{"ax ssh t && echo done", `"&"`},
		{"ax ssh t | tee out", `"|"`},
		{"ax ssh t > out", `">"`},
		{"ax $HOME", `"$"`},
		{"ax $(whoami)", `"$"`},
		{"ax `whoami`", "\"`\""},
		{`ax "$HOME"`, "double quotes"},
		{"ax \"`id`\"", "double quotes"},
		{`ax \`, "backslash"},
	}
	for _, tt := range tests {
		got, err := Split(tt.in)
		if err == nil {
			t.Errorf("Split(%q) = %q, want an error", tt.in, got)
			continue
		}
		if !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("Split(%q) error = %q, want it to contain %q", tt.in, err, tt.wantErr)
		}
	}
}
