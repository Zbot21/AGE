package story

import (
	"bufio"
	"encoding/json"
	"io"

	"github.com/Zbot21/AGE/pkg/archive"
)

// JSONL writes a run as AGE_STORY_V1_JSONL: one JSON record per line, first "meta",
// then an "actor" for everybody, then for each step its "action", "beat" and
// "channel_msg" records.
func JSONL(w io.Writer, r *archive.Reader, opts Options) (Report, error) {
	out := lines(w)
	rep, err := export(r, &opts, jsonlSink{out, &opts})
	return rep, errorOf(err, out.w.Flush())
}

type lineWriter struct {
	w *bufio.Writer
	*json.Encoder
}

func lines(w io.Writer) lineWriter {
	b := bufio.NewWriterSize(w, 1<<16)
	enc := json.NewEncoder(b)
	enc.SetEscapeHTML(false)
	return lineWriter{b, enc}
}

type jsonlSink struct {
	out  lineWriter
	opts *Options
}

func (s jsonlSink) begin(m *archive.RunMeta, o archive.RunOutcome) error {
	if err := s.out.Encode(newMeta(m, o, s.opts)); err != nil {
		return err
	}
	for i := range m.Actors {
		if err := s.out.Encode(newActor(&m.Actors[i])); err != nil {
			return err
		}
	}
	return nil
}

func (s jsonlSink) step(uint64) error                                      { return nil }
func (s jsonlSink) action(_ *archive.ActionRecord, rec actionRecord) error { return s.out.Encode(rec) }
func (s jsonlSink) beat(_ *archive.EventRecord, rec beatRecord) error      { return s.out.Encode(rec) }
func (s jsonlSink) message(rec messageRecord) error                        { return s.out.Encode(rec) }
func (s jsonlSink) end(*Report) error                                      { return nil }
