package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestWriteVersionIsBare(t *testing.T) {
	orig := version
	t.Cleanup(func() { version = orig })
	version = "v1.2.3"

	var buf bytes.Buffer
	writeVersion(&buf)

	if got, want := buf.String(), "v1.2.3\n"; got != want {
		t.Fatalf("writeVersion() = %q, want %q", got, want)
	}
}

func TestWriteUsageEndsWithModuleFooter(t *testing.T) {
	orig := version
	t.Cleanup(func() { version = orig })
	version = "v1.2.3"

	var buf bytes.Buffer
	writeUsage(&buf)

	got := buf.String()
	if !strings.HasPrefix(got, "rerun - ") {
		t.Fatalf("usage does not start with \"rerun - \": %q", got)
	}
	if !strings.HasSuffix(got, "\n\n"+modulePath+" v1.2.3\n") {
		t.Fatalf("usage does not end with blank line and module footer: %q", got)
	}
	if strings.HasSuffix(got, "\n\n\n") {
		t.Fatalf("usage ends with extra blank lines: %q", got)
	}
}
