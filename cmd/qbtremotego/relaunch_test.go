package main

import (
	"errors"
	"os/exec"
	"testing"
)

func TestRelaunchStartsExecutableWithoutArguments(t *testing.T) {
	var started *exec.Cmd
	err := relaunch("/opt/qbtremotego", func(cmd *exec.Cmd) error {
		started = cmd
		return nil
	})
	if err != nil {
		t.Fatalf("relaunch: %v", err)
	}
	// Replaying the startup arguments would add the same torrents again.
	if started == nil || started.Path != "/opt/qbtremotego" || len(started.Args) != 1 {
		t.Fatalf("started = %+v, want the executable alone", started)
	}
}

func TestRelaunchReportsStartError(t *testing.T) {
	boom := errors.New("boom")
	err := relaunch("/opt/qbtremotego", func(*exec.Cmd) error { return boom })
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
}
