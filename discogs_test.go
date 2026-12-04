package discogs

import (
	"context"
	"errors"
	"testing"
	"time"

	pb "github.com/brotherlogic/discogs/proto"
)

type blockingDownloader struct {
	receivedDeadline time.Time
	hasDeadline      bool
}

func (b *blockingDownloader) Download(ctx context.Context, url string) (string, error) {
	b.receivedDeadline, b.hasDeadline = ctx.Deadline()
	<-ctx.Done()
	return "", ctx.Err()
}

type recordingDownloader struct {
	receivedDeadline time.Time
	hasDeadline      bool
	response         string
}

func (r *recordingDownloader) Download(ctx context.Context, url string) (string, error) {
	r.receivedDeadline, r.hasDeadline = ctx.Deadline()
	return r.response, nil
}

const validStatsHTML = `<script id="dsdata">{"data":{"Release:{\"discogsId\":123}":{"discogsId":123,"statistics":{"min":{"amount":10},"median":{"amount":20},"max":{"amount":30}}}}}</script>`

func TestGetReleaseStats_DownloaderContextCancellation(t *testing.T) {
	dl := &blockingDownloader{}
	client := &prodClient{
		getter: &testGetter{},
		user:   &pb.User{Username: "brotherlogic"},
	}
	client.SetDownloader(dl)

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)

	errCh := make(chan error, 1)
	go func() {
		_, err := client.GetReleaseStats(ctx, 123)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("GetReleaseStats hung despite context cancellation")
	}
}

func TestGetReleaseStats_DownloaderTighterDeadlinePreserved(t *testing.T) {
	dl := &blockingDownloader{}
	client := &prodClient{
		getter: &testGetter{},
		user:   &pb.User{Username: "brotherlogic"},
	}
	client.SetDownloader(dl)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	callerDeadline, _ := ctx.Deadline()

	errCh := make(chan error, 1)
	go func() {
		_, err := client.GetReleaseStats(ctx, 123)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
		if !dl.hasDeadline {
			t.Fatalf("expected downloader context to have a deadline")
		}
		if dl.receivedDeadline.After(callerDeadline) {
			t.Fatalf("expected downloader deadline %v <= caller deadline %v", dl.receivedDeadline, callerDeadline)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("GetReleaseStats hung despite caller deadline")
	}
}

func TestGetReleaseStats_DownloaderDefaultTimeoutApplied(t *testing.T) {
	t.Run("background context gets default timeout", func(t *testing.T) {
		dl := &recordingDownloader{response: validStatsHTML}
		client := &prodClient{
			getter: &testGetter{},
			user:   &pb.User{Username: "brotherlogic"},
		}
		client.SetDownloader(dl)

		if _, err := client.GetReleaseStats(context.Background(), 123); err != nil {
			t.Fatalf("GetReleaseStats failed: %v", err)
		}
		if !dl.hasDeadline {
			t.Fatalf("expected downloader context to have a deadline")
		}
		rem := time.Until(dl.receivedDeadline)
		if rem <= 0 || rem > DEFAULT_DOWNLOAD_TIMEOUT {
			t.Fatalf("expected remaining deadline in (0, %v], got %v", DEFAULT_DOWNLOAD_TIMEOUT, rem)
		}
	})

	t.Run("long caller timeout is capped", func(t *testing.T) {
		dl := &recordingDownloader{response: validStatsHTML}
		client := &prodClient{
			getter: &testGetter{},
			user:   &pb.User{Username: "brotherlogic"},
		}
		client.SetDownloader(dl)

		ctx, cancel := context.WithTimeout(context.Background(), 1*time.Hour)
		defer cancel()

		if _, err := client.GetReleaseStats(ctx, 123); err != nil {
			t.Fatalf("GetReleaseStats failed: %v", err)
		}
		if !dl.hasDeadline {
			t.Fatalf("expected downloader context to have a deadline")
		}
		rem := time.Until(dl.receivedDeadline)
		if rem <= 0 || rem > DEFAULT_DOWNLOAD_TIMEOUT {
			t.Fatalf("expected remaining deadline in (0, %v], got %v", DEFAULT_DOWNLOAD_TIMEOUT, rem)
		}
	})
}

func TestGetReleaseStats_DownloaderDefaultTimeoutEnforced(t *testing.T) {
	dl := &blockingDownloader{}
	client := &prodClient{
		getter:          &testGetter{},
		user:            &pb.User{Username: "brotherlogic"},
		downloadTimeout: 50 * time.Millisecond,
	}
	client.SetDownloader(dl)

	errCh := make(chan error, 1)
	go func() {
		_, err := client.GetReleaseStats(context.Background(), 123)
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("GetReleaseStats hung despite configured downloadTimeout")
	}
}

func TestGetReleaseStats_DownloaderNilContext(t *testing.T) {
	dl := &recordingDownloader{response: validStatsHTML}
	client := &prodClient{
		getter: &testGetter{},
		user:   &pb.User{Username: "brotherlogic"},
	}
	client.SetDownloader(dl)

	//nolint:staticcheck // Intentionally testing nil context guard.
	if _, err := client.GetReleaseStats(nil, 123); err != nil {
		t.Fatalf("GetReleaseStats failed with nil context: %v", err)
	}
	if !dl.hasDeadline {
		t.Fatalf("expected downloader context to have a deadline")
	}
	rem := time.Until(dl.receivedDeadline)
	if rem <= 0 || rem > DEFAULT_DOWNLOAD_TIMEOUT {
		t.Fatalf("expected remaining deadline in (0, %v], got %v", DEFAULT_DOWNLOAD_TIMEOUT, rem)
	}
}
