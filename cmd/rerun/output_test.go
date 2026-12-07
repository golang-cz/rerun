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

func TestWriteUsageStartsWithModuleHeader(t *testing.T) {
	orig := version
	t.Cleanup(func() { version = orig })
	version = "v1.2.3"

	var buf bytes.Buffer
	writeUsage(&buf)

	want := "github.com/golang-cz/rerun v1.2.3\n\n" + usage
	if got := buf.String(); got != want {
		t.Fatalf("writeUsage() = %q, want prefix %q", got, want)
	}
	if !strings.HasPrefix(buf.String(), modulePath+" ") {
		t.Fatalf("usage does not start with module header: %q", buf.String())
	}
}
