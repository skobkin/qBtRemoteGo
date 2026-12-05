package logging

import (
	"context"
	"encoding"
	"fmt"
	"log/slog"
	"reflect"

	"github.com/skobkin/qbtremotego/internal/secretscrub"
)

// scrubHandler scrubs registered secrets from every record before it reaches
// the delegate handler. It is the backstop for whatever still carries
// credential material at write time.
//
// Secrets are learned while the app runs, so nothing is scrubbed ahead of
// time: the wrapper buffers the With/WithGroup timeline itself and rebuilds
// the whole record at Handle time with the scrubber of that moment. The
// timeline matters because slog groups are positional: WithGroup opens its
// group only for attributes attached after it.
type scrubHandler struct {
	source  func() *secretscrub.Scrubber
	next    slog.Handler
	entries []scrubEntry
}

// scrubEntry is one step of the With/WithGroup timeline.
type scrubEntry struct {
	group string    // non-empty: a group opened here
	attr  slog.Attr // valid when group is empty
}

func newScrubHandler(source func() *secretscrub.Scrubber, next slog.Handler) slog.Handler {
	return &scrubHandler{source: source, next: next}
}

func (h *scrubHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *scrubHandler) Handle(ctx context.Context, record slog.Record) error {
	scrubber := h.source()
	rebuilt := slog.NewRecord(record.Time, record.Level, scrubber.Scrub(record.Message), record.PC)

	callAttrs := make([]slog.Attr, 0, record.NumAttrs())
	record.Attrs(func(attr slog.Attr) bool {
		callAttrs = append(callAttrs, attr)

		return true
	})
	rebuilt.AddAttrs(h.rebuild(scrubber, callAttrs)...)

	return h.next.Handle(ctx, rebuilt)
}

// rebuild folds the timeline plus the per-call attributes into the scrubbed
// attribute tree slog would have produced.
func (h *scrubHandler) rebuild(scrubber *secretscrub.Scrubber, callAttrs []slog.Attr) []slog.Attr {
	type frame struct {
		name  string
		attrs []slog.Attr
	}

	// The root frame holds everything attached before the first group.
	frames := []frame{{}}
	add := func(attr slog.Attr) {
		last := len(frames) - 1
		frames[last].attrs = append(frames[last].attrs, scrubAttr(scrubber, attr))
	}
	for _, entry := range h.entries {
		if entry.group != "" {
			frames = append(frames, frame{name: scrubber.Scrub(entry.group)})

			continue
		}
		add(entry.attr)
	}
	// Per-call attributes land in the innermost open group.
	for _, attr := range callAttrs {
		add(attr)
	}

	// A group left without attributes is omitted by the delegate.
	for len(frames) > 1 {
		inner := frames[len(frames)-1]
		frames = frames[:len(frames)-1]
		parent := len(frames) - 1
		frames[parent].attrs = append(frames[parent].attrs,
			slog.Attr{Key: inner.name, Value: slog.GroupValue(inner.attrs...)})
	}

	return frames[0].attrs
}

func (h *scrubHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	entries := make([]scrubEntry, 0, len(h.entries)+len(attrs))
	entries = append(entries, h.entries...)
	for _, attr := range attrs {
		entries = append(entries, scrubEntry{attr: attr})
	}

	return &scrubHandler{source: h.source, next: h.next, entries: entries}
}

func (h *scrubHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	entries := make([]scrubEntry, 0, len(h.entries)+1)
	entries = append(entries, h.entries...)
	entries = append(entries, scrubEntry{group: name})

	return &scrubHandler{source: h.source, next: h.next, entries: entries}
}

// scrubAttr scrubs an attribute's key and value. A value of any other kind
// than the scalar ones is rendered here, the way the text handler would, so
// that exactly the inspected text is written.
func scrubAttr(scrubber *secretscrub.Scrubber, attr slog.Attr) slog.Attr {
	attr.Key = scrubber.Scrub(attr.Key)
	attr.Value = attr.Value.Resolve()

	switch attr.Value.Kind() {
	case slog.KindString:
		attr.Value = slog.StringValue(scrubber.Scrub(attr.Value.String()))
	case slog.KindGroup:
		// Group() exposes the caller's slice, so the children are copied.
		source := attr.Value.Group()
		children := make([]slog.Attr, len(source))
		for i := range source {
			children[i] = scrubAttr(scrubber, source[i])
		}
		attr.Value = slog.GroupValue(children...)
	case slog.KindAny:
		// An empty Attr is dropped by slog and must stay empty.
		if attr.Key == "" && attr.Value.Any() == nil {
			return attr
		}
		// The text handler always quotes byte slices, which a string value
		// would not reproduce, so a clean one is passed on as it is.
		if data, ok := byteSlice(attr.Value.Any()); ok {
			if scrubber.Contains(string(data)) {
				attr.Value = slog.StringValue(scrubber.Scrub(string(data)))
			}

			return attr
		}
		attr.Value = slog.StringValue(scrubber.Scrub(renderText(attr.Value.Any())))
	}

	return attr
}

// byteSlice returns the bytes of a value the text handler writes as a byte
// slice: any slice of bytes, named types included, without a text form of its
// own.
func byteSlice(value any) ([]byte, bool) {
	if _, ok := value.(encoding.TextMarshaler); ok {
		return nil, false
	}
	kind := reflect.TypeOf(value)
	if kind == nil || kind.Kind() != reflect.Slice || kind.Elem().Kind() != reflect.Uint8 {
		return nil, false
	}

	return reflect.ValueOf(value).Bytes(), true
}

// renderText renders a value as slog.TextHandler does.
func renderText(value any) (text string) {
	defer func() {
		if r := recover(); r != nil {
			if v := reflect.ValueOf(value); v.Kind() == reflect.Pointer && v.IsNil() {
				text = "<nil>"

				return
			}
			text = fmt.Sprintf("!PANIC: %v", r)
		}
	}()

	if marshaler, ok := value.(encoding.TextMarshaler); ok {
		data, err := marshaler.MarshalText()
		if err != nil {
			return fmt.Sprintf("!ERROR:%v", err)
		}

		return string(data)
	}

	return fmt.Sprintf("%+v", value)
}
