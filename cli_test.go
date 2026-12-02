package main

import (
	"strings"
	"testing"
)

func TestExecScriptAcceptsInlineCompoundCommands(t *testing.T) {
	want := "cd /srv/app && echo ready; uname -a"
	got, err := execScript([]string{"host", "--", "cd /srv/app && echo ready; uname -a"}, strings.NewReader(""), true)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("script = %q, want %q", got, want)
	}
}

func TestExecScriptReadsMultilineStdin(t *testing.T) {
	want := "set -e\nprintf 'hello\\n'\nid"
	got, err := execScript([]string{"host"}, strings.NewReader(want), false)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("script = %q, want %q", got, want)
	}
}

func TestExecScriptRejectsMissingOrInteractiveScript(t *testing.T) {
	if _, err := execScript([]string{"host"}, strings.NewReader(""), true); err == nil {
		t.Fatal("expected interactive empty input to fail")
	}
	if _, err := execScript([]string{"host", "echo", "oops"}, strings.NewReader(""), true); err == nil {
		t.Fatal("expected missing -- separator to fail")
	}
}
