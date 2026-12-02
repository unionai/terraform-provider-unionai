package provider

import (
	"os"
	"os/exec"
	"testing"
)

// requireTerraform gates the tests that drive the real Terraform CLI against an in-process fake.
//
// Locally a missing CLI skips the test, so `go test ./...` works on a machine without Terraform.
// CI sets REQUIRE_TERRAFORM=1, which turns the skip into a failure: without it a workflow that
// forgets to install Terraform reports green while running none of these tests.
func requireTerraform(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err == nil {
		return
	}
	if os.Getenv("REQUIRE_TERRAFORM") != "" {
		t.Fatal("terraform CLI not found in PATH and REQUIRE_TERRAFORM is set")
	}
	t.Skip("terraform CLI not found in PATH")
}
