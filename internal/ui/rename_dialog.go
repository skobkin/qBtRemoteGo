package ui

import (
	"fmt"

	"fyne.io/fyne/v2"
	"fyne.io/fyne/v2/container"
	"fyne.io/fyne/v2/dialog"
	"fyne.io/fyne/v2/widget"
)

// renameDialogSpec describes a single-name rename dialog.
type renameDialogSpec struct {
	title   string
	initial string
	// failure prefixes a rejected rename in the dialog, e.g. "rename torrent".
	failure string
	// validate is optional. It runs on the UI thread before submit and its error
	// is shown inside the dialog.
	validate func(name string) error
	// submit sends the rename request. It runs off the UI thread.
	submit func(name string) error
	// done is optional. It runs on the UI thread after submit returned and the
	// dialog was updated (closed on success, error shown otherwise).
	done func(name string, err error)
}

// renameDialog is a modal name prompt that stays open when the rename is
// rejected, so the typed name is kept and the error is shown next to it. It
// closes only after a successful rename or on Cancel.
type renameDialog struct {
	window  fyne.Window
	spec    renameDialogSpec
	entry   *widget.Entry
	status  *widget.Label
	scroll  *container.Scroll
	rename  *widget.Button
	cancel  *widget.Button
	dialog  *dialog.CustomDialog
	pending bool
}

func newRenameDialog(window fyne.Window, spec renameDialogSpec) *renameDialog {
	d := &renameDialog{window: window, spec: spec}

	d.entry = widget.NewEntry()
	d.entry.SetText(spec.initial)
	d.entry.OnSubmitted = func(string) { d.confirm() }

	d.status, d.scroll = newPinnedStatus()
	d.status.Importance = widget.DangerImportance

	d.rename = widget.NewButton("Rename", d.confirm)
	d.rename.Importance = widget.HighImportance
	d.cancel = widget.NewButton("Cancel", func() { d.dialog.Hide() })

	content := container.NewVBox(widget.NewForm(widget.NewFormItem("Name", d.entry)), d.scroll)
	d.dialog = dialog.NewCustomWithoutButtons(spec.title, content, window)
	d.dialog.SetButtons([]fyne.CanvasObject{d.cancel, d.rename})

	return d
}

func (d *renameDialog) show() {
	d.dialog.Resize(relativeDialogSize(d.window.Canvas().Size(), d.dialog.MinSize(), 0.5))
	d.dialog.Show()
	d.window.Canvas().Focus(d.entry)
}

// confirm validates the name and sends the rename request. Must be called on
// the UI thread.
func (d *renameDialog) confirm() {
	if d.pending {
		return
	}
	name := d.entry.Text
	if d.spec.validate != nil {
		if err := d.spec.validate(name); err != nil {
			d.showError(err)

			return
		}
	}
	d.status.SetText("")
	d.setPending(true)

	go func() {
		err := d.spec.submit(name)
		fyne.Do(func() {
			d.setPending(false)
			if err != nil {
				d.showError(err)
			} else {
				d.dialog.Hide()
			}
			if d.spec.done != nil {
				d.spec.done(name, err)
			}
		})
	}()
}

func (d *renameDialog) setPending(pending bool) {
	d.pending = pending
	if pending {
		d.entry.Disable()
		d.rename.Disable()
		d.cancel.Disable()

		return
	}
	d.entry.Enable()
	d.rename.Enable()
	d.cancel.Enable()
}

func (d *renameDialog) showError(err error) {
	if d.spec.failure != "" {
		err = fmt.Errorf("%s: %w", d.spec.failure, err)
	}
	d.status.SetText(err.Error())
	d.scroll.ScrollToTop()
	d.window.Canvas().Focus(d.entry)
}
