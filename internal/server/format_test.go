package server

import (
	"testing"

	"go.lsp.dev/protocol"
)

func TestFullDocumentEdit(t *testing.T) {
	tests := []struct {
		name      string
		content   string
		formatted string
		wantEdits int
		wantEnd   protocol.Position
	}{
		{name: "identical content yields no edits", content: "<?php\n", formatted: "<?php\n", wantEdits: 0},
		{name: "trailing newline ends at empty last line", content: "<?php\n$a=1;\n", formatted: "<?php\n$a = 1;\n", wantEdits: 1, wantEnd: protocol.Position{Line: 2, Character: 0}},
		{name: "no trailing newline ends at last char", content: "<?php\n$a=1;", formatted: "<?php\n$a = 1;", wantEdits: 1, wantEnd: protocol.Position{Line: 1, Character: 5}},
		{name: "empty content", content: "", formatted: "<?php\n", wantEdits: 1, wantEnd: protocol.Position{Line: 0, Character: 0}},
		{name: "single line without newline", content: "<?php echo 1;", formatted: "<?php echo 1;\n", wantEdits: 1, wantEnd: protocol.Position{Line: 0, Character: 13}},
		// "// café" is 8 bytes but 7 UTF-16 code units.
		{name: "2-byte last line counts code units", content: "<?php\n// café", formatted: "<?php\n\n// café", wantEdits: 1, wantEnd: protocol.Position{Line: 1, Character: 7}},
		// "// 日本" is 9 bytes but 5 UTF-16 code units.
		{name: "3-byte last line counts code units", content: "<?php\n// 日本", formatted: "<?php\n\n// 日本", wantEdits: 1, wantEnd: protocol.Position{Line: 1, Character: 5}},
		// "// 😀" is 7 bytes; the emoji is a surrogate pair, so 5 code units.
		{name: "astral last line counts surrogate pair", content: "<?php\n// 😀", formatted: "<?php\n\n// 😀", wantEdits: 1, wantEnd: protocol.Position{Line: 1, Character: 5}},
		{name: "non-ascii before trailing newline ends at empty last line", content: "<?php\n// 😀\n", formatted: "<?php\n\n// 😀\n", wantEdits: 1, wantEnd: protocol.Position{Line: 2, Character: 0}},
		{name: "crlf with trailing newline ends at empty last line", content: "<?php\r\n$a=1;\r\n", formatted: "<?php\r\n$a = 1;\r\n", wantEdits: 1, wantEnd: protocol.Position{Line: 2, Character: 0}},
		{name: "crlf without trailing newline ends at last char", content: "<?php\r\n$a=1;", formatted: "<?php\r\n$a = 1;", wantEdits: 1, wantEnd: protocol.Position{Line: 1, Character: 5}},
		// Lines split on "\n" only: a trailing lone "\r" counts as a character
		// on the last line.
		{name: "trailing lone cr counts as a character", content: "<?php\n$a=1;\r", formatted: "<?php\n$a = 1;\r", wantEdits: 1, wantEnd: protocol.Position{Line: 1, Character: 6}},
		{name: "identical non-ascii content yields no edits", content: "<?php\n// 😀", formatted: "<?php\n// 😀", wantEdits: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			edits := fullDocumentEdit(tt.content, tt.formatted)
			if len(edits) != tt.wantEdits {
				t.Fatalf("got %d edits, want %d", len(edits), tt.wantEdits)
			}
			if tt.wantEdits == 0 {
				return
			}
			if edits[0].Range.Start != (protocol.Position{}) {
				t.Errorf("start = %+v, want 0:0", edits[0].Range.Start)
			}
			if edits[0].Range.End != tt.wantEnd {
				t.Errorf("end = %+v, want %+v", edits[0].Range.End, tt.wantEnd)
			}
			if edits[0].NewText != tt.formatted {
				t.Errorf("NewText = %q, want %q", edits[0].NewText, tt.formatted)
			}
		})
	}
}
