package main

import "testing"

func TestNewRootCmd(t *testing.T) {
	cmd := newRootCmd()

	if cmd.Use != "buoy" {
		t.Errorf("Use = %q, want %q", cmd.Use, "buoy")
	}
	if cmd.Short == "" {
		t.Error("Short description is empty")
	}
}
