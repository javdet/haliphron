package entrypoint

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	runv1 "github.com/automagicops/haliphron/api/run/v1"
)

// heldUploader keeps every chunk it is given, and holds the first upload until
// the test lets it go: a chunk that is still on the wire when the next flush
// comes.
type heldUploader struct {
	Uploader
	entered chan struct{}
	release chan error
	chunks  [][]byte
	keys    []string
}

func (u *heldUploader) PostUnder(_ context.Context, _, suffix string, body []byte, _ string) (*runv1.ObjectRef, error) {
	if u.entered != nil {
		entered := u.entered
		u.entered = nil
		close(entered)
		if err := <-u.release; err != nil {
			return nil, err
		}
	}
	u.chunks = append(u.chunks, body)
	u.keys = append(u.keys, suffix)
	return &runv1.ObjectRef{Key: suffix}, nil
}

// flushDuringAnUpload flushes while another flush's upload is on the wire, as
// persist does when the interval has just fired, and then ends that upload with
// uploadErr.
func flushDuringAnUpload(t *testing.T, uploadErr error) (*LogSink, *heldUploader, *Checkpoint) {
	t.Helper()
	log, err := NewLogSink(filepath.Join(t.TempDir(), "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = log.Close() })

	entered := make(chan struct{})
	up := &heldUploader{entered: entered, release: make(chan error, 1)}
	cp := &Checkpoint{}
	ctx := context.Background()

	_, _ = log.Write([]byte("written before the interval fired\n"))
	background := make(chan error, 1)
	go func() { background <- log.Flush(ctx, up, cp) }()
	<-entered

	_, _ = log.Write([]byte("written while the chunk was on the wire\n"))
	second := make(chan error, 1)
	go func() { second <- log.Flush(ctx, up, cp) }()
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("the second flush: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a flush waited for another one's upload; persist would not be recorded " +
			"until a stalled log chunk went through")
	}

	up.release <- uploadErr
	if err := <-background; !errors.Is(err, uploadErr) {
		t.Fatalf("the first flush returned %v, want %v", err, uploadErr)
	}
	return log, up, cp
}

// Two flushes that both took the same bytes used to move the offset twice, past
// the end of the log, and the next flush panicked. That one is finalize's, so
// the report and the run's cost went with it.
func TestAFlushDuringAnUploadNeitherRepeatsNorLosesLog(t *testing.T) {
	for _, tc := range []struct {
		name      string
		uploadErr error
	}{
		{"the upload succeeds", nil},
		{"the upload fails", errors.New("the controller is restarting")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, up, cp := flushDuringAnUpload(t, tc.uploadErr)

			// finalize's flush: the background uploader has stopped.
			if err := log.Flush(context.Background(), up, cp); err != nil {
				t.Fatalf("the last flush: %v", err)
			}
			if got, want := bytes.Join(up.chunks, nil), log.Bytes(); !bytes.Equal(got, want) {
				t.Errorf("the chunks %v add up to\n%s\nand the log is\n%s", up.keys, got, want)
			}
		})
	}
}
