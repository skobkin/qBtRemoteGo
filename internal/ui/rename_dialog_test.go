package ui

import (
	"errors"
	"strings"
	"testing"
	"time"

	"fyne.io/fyne/v2/test"
)

func TestRenameDialogKeepsNameAndShowsErrorWhenRejected(t *testing.T) {
	window := test.NewWindow(nil)
	defer window.Close()

	submitted := make(chan string, 1)
	finished := make(chan error, 1)
	rd := newRenameDialog(window, renameDialogSpec{
		title:   "Rename file",
		initial: "old.bin",
		failure: "rename file",
		submit: func(name string) error {
			submitted <- name

			return errors.New("target already exists")
		},
		done: func(_ string, err error) { finished <- err },
	})
	rd.show()

	rd.entry.SetText("typed.bin")
	test.Tap(rd.rename)

	if got := <-submitted; got != "typed.bin" {
		t.Fatalf("submitted name = %q, want typed.bin", got)
	}
	if err := waitRenameDone(t, finished); err == nil {
		t.Fatal("done received nil error, want the rejection")
	}
	if got := len(window.Canvas().Overlays().List()); got != 1 {
		t.Fatalf("overlays after rejected rename = %d, want the dialog to stay open", got)
	}
	if rd.entry.Text != "typed.bin" {
		t.Fatalf("entry text = %q, want the typed name kept", rd.entry.Text)
	}
	if want := "rename file: target already exists"; !strings.Contains(rd.status.Text, want) {
		t.Fatalf("status = %q, want it to contain %q", rd.status.Text, want)
	}
	if rd.rename.Disabled() || rd.entry.Disabled() || rd.cancel.Disabled() {
		t.Fatal("controls must be enabled again after a rejected rename")
	}
}

// Esc in the main window removes the overlay even while the request runs; the
// failure must still reach the user.
func TestRenameDialogShowsErrorWhenDismissedWhilePending(t *testing.T) {
	window := test.NewWindow(nil)
	defer window.Close()

	release := make(chan struct{})
	finished := make(chan error, 1)
	rd := newRenameDialog(window, renameDialogSpec{
		title:   "Rename file",
		initial: "old.bin",
		failure: "rename file",
		submit: func(string) error {
			<-release

			return errors.New("target already exists")
		},
		done: func(_ string, err error) { finished <- err },
	})
	rd.show()
	test.Tap(rd.rename)

	overlays := window.Canvas().Overlays()
	overlays.Remove(overlays.Top())
	close(release)

	if err := waitRenameDone(t, finished); err == nil {
		t.Fatal("done received nil error, want the rejection")
	}
	if got := len(overlays.List()); got != 1 {
		t.Fatalf("overlays after a failure behind a dismissed dialog = %d, want an error dialog", got)
	}
	if rd.status.Text != "" {
		t.Fatalf("status = %q, want the error outside the dismissed dialog", rd.status.Text)
	}
}

func TestRenameDialogValidationErrorDoesNotSubmit(t *testing.T) {
	window := test.NewWindow(nil)
	defer window.Close()

	rd := newRenameDialog(window, renameDialogSpec{
		title:    "Rename file",
		initial:  "old.bin",
		failure:  "rename file",
		validate: func(string) error { return errors.New("name is required") },
		submit: func(string) error {
			t.Error("submit must not run after a validation error")

			return nil
		},
	})
	rd.show()

	test.Tap(rd.rename)

	if got := len(window.Canvas().Overlays().List()); got != 1 {
		t.Fatalf("overlays = %d, want the dialog to stay open", got)
	}
	if want := "rename file: name is required"; !strings.Contains(rd.status.Text, want) {
		t.Fatalf("status = %q, want it to contain %q", rd.status.Text, want)
	}
}

func TestRenameDialogClosesOnSuccess(t *testing.T) {
	window := test.NewWindow(nil)
	defer window.Close()

	finished := make(chan error, 1)
	rd := newRenameDialog(window, renameDialogSpec{
		title:   "Rename file",
		initial: "old.bin",
		submit:  func(string) error { return nil },
		done:    func(_ string, err error) { finished <- err },
	})
	rd.show()

	rd.entry.SetText("new.bin")
	test.Tap(rd.rename)

	if err := waitRenameDone(t, finished); err != nil {
		t.Fatalf("done received %v, want nil", err)
	}
	if got := len(window.Canvas().Overlays().List()); got != 0 {
		t.Fatalf("overlays after a successful rename = %d, want the dialog closed", got)
	}
}

func waitRenameDone(t *testing.T, finished <-chan error) error {
	t.Helper()
	select {
	case err := <-finished:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("rename dialog did not finish")

		return nil
	}
}
