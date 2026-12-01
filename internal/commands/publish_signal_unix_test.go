//go:build unix

package commands

import (
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A real SIGINT reaches the command's handler: the wait stops and the result is still printed.
func TestServicePublishSigintWhileWaiting(t *testing.T) {
	shortSchemaWait(t, time.Hour, time.Hour)
	d, _ := schemaServer(t, "compiling", func(w http.ResponseWriter) {
		io.WriteString(w, compilingBody)
		go func() {
			time.Sleep(20 * time.Millisecond)
			_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		}()
	})
	file := writeFixture(t, "store.json", schemaDefinitionFixture)

	out, _, err := runSplit(t, newServicePublishCmd(d), "-f", file, "--service-id", "svc_1")
	if err == nil || !strings.HasPrefix(err.Error(), "interrupted while waiting for the schema compile") {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(out, `"versionId": "ver-1"`) {
		t.Errorf("stdout = %s", out)
	}
}
