package agentsdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/airlockrun/agentsdk/wire"
)

type fileRange struct{ start, end int64 }

var errSnapshotChanged = errors.New("agentsdk: file changed during open")

const maxSnapshotRetries = 2

func (a *Agent) readSnapshotRef(ctx context.Context, path string) (FileRef, error) {
	var response struct {
		FileRef
		SnapshotETag string `json:"snapshotETag"`
	}
	response.Size = -1
	if err := a.client.doJSON(ctx, http.MethodPost, "/api/agent/storage/ref", wire.StorageFileRefRequest{Path: path}, &response); err != nil {
		return FileRef{}, err
	}
	if response.SnapshotETag == "" {
		return FileRef{}, errors.New("agentsdk: file reads require Airlock with snapshot validation; upgrade Airlock first")
	}
	if response.ID == "" || response.ContentID == "" || response.Size < 0 || response.Path != "/apps/"+a.agentID+"/"+path || response.SnapshotETag != strconv.Quote(response.ContentID) {
		return FileRef{}, fmt.Errorf("agentsdk: invalid snapshot reference for %q", path)
	}
	return response.FileRef, ctx.Err()
}

func (a *Agent) openSnapshot(ctx context.Context, path string, requested *fileRange, seek bool) (io.ReadCloser, error) {
	cache := a.fileCache
	for retries := 0; ; {
		if !a.runtimeAvailable() {
			return nil, a.runtimeUnavailable("file read")
		}
		ref, err := a.readSnapshotRef(ctx, path)
		if err != nil {
			return nil, err
		}
		if requested != nil {
			src, err := a.openSnapshotRange(ctx, path, ref, *requested)
			if err == errSnapshotChanged && retries < maxSnapshotRetries {
				retries++
				continue
			}
			return src, err
		}
		hit, fill, wait, err := cache.acquire(ref, nil, seek)
		if err != nil && (seek || !a.runtimeAvailable()) {
			return nil, err
		}
		if hit != nil {
			return hit, nil
		}
		if wait != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-wait:
				continue // reauthorize the path after another caller's fill
			}
		}
		src, err := a.fetchSnapshot(ctx, path, ref, nil)
		if err != nil {
			if fill != nil {
				cache.abort(fill)
			}
			if err == errSnapshotChanged && retries < maxSnapshotRetries {
				retries++
				continue
			}
			return nil, err
		}
		if fill == nil {
			return src, nil
		}
		if seek {
			_, copyErr := io.Copy(fill.tmp, src)
			closeErr := src.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				cache.abort(fill)
				return nil, err
			}
			file, err := cache.publish(ctx, fill)
			if err != nil {
				return nil, err
			}
			return file, nil
		}
		src.cache, src.fill = cache, fill
		src.stop = context.AfterFunc(ctx, func() { cache.abort(fill) })
		return src, nil
	}
}

// openSnapshotRange uses the caller's freshly authorized snapshot. Callers
// deriving offsets from its size must recalculate them on errSnapshotChanged.
func (a *Agent) openSnapshotRange(ctx context.Context, path string, ref FileRef, window fileRange) (io.ReadCloser, error) {
	if window.start >= ref.Size {
		return nil, fmt.Errorf("agentsdk: openFileRange %s: status 416: invalid range", path)
	}
	window.end = min(window.end, ref.Size-1)
	hit, _, _, err := a.fileCache.acquire(ref, &window, false)
	if err != nil && !a.runtimeAvailable() {
		return nil, err
	}
	if hit != nil {
		return hit, nil
	}
	src, err := a.fetchSnapshot(ctx, path, ref, &window)
	if err != nil {
		return nil, err
	}
	return src, nil
}

func (a *Agent) fetchSnapshot(ctx context.Context, path string, ref FileRef, window *fileRange) (*snapshotStream, error) {
	req, err := a.client.newRequest(ctx, http.MethodGet, "/api/agent/storage/"+escapeStoragePath(path), nil)
	if err != nil {
		return nil, err
	}
	tag := strconv.Quote(ref.ContentID)
	req.Header.Set("If-Match", tag)
	req.Header.Set("Accept-Encoding", "identity")
	status, size, contentRange := http.StatusOK, ref.Size, ""
	if window != nil {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", window.start, window.end))
		status, size = http.StatusPartialContent, window.end-window.start+1
		contentRange = fmt.Sprintf("bytes %d-%d/%d", window.start, window.end, ref.Size)
	}
	resp, err := a.client.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != status {
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusNotFound:
			return nil, ErrNotFound
		case http.StatusPreconditionFailed:
			return nil, errSnapshotChanged
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if err := storageDirectoryResponseError(b); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("agentsdk: openFile %s: status %d: %s", path, resp.StatusCode, b)
	}
	if resp.Header.Get("ETag") != tag || len(resp.Header.Values("ETag")) != 1 ||
		resp.Header.Get("Content-Range") != contentRange || len(resp.Header.Values("Content-Range")) > 1 ||
		(resp.ContentLength >= 0 && resp.ContentLength != size) {
		resp.Body.Close()
		return nil, fmt.Errorf("agentsdk: invalid snapshot response for %q", path)
	}
	return &snapshotStream{ctx: ctx, body: resp.Body, left: size}, nil
}

// snapshotStream verifies length even for chunked responses. A tee is strictly
// opportunistic: disk errors release its reservation without failing the read.
type snapshotStream struct {
	ctx     context.Context
	body    io.ReadCloser
	left    int64
	cache   *fileCache
	fill    *cacheEntry
	stop    func() bool
	teeDone bool // owned by Read; Close may independently abort the reservation
}

func (s *snapshotStream) Read(p []byte) (int, error) {
	n, err := s.body.Read(p)
	if int64(n) > s.left {
		n, err = int(s.left), errors.New("agentsdk: snapshot exceeds declared size")
	}
	s.left -= int64(n)
	if err == io.EOF && s.left != 0 {
		err = io.ErrUnexpectedEOF
	}
	if s.fill != nil && !s.teeDone {
		_, writeErr := s.fill.tmp.Write(p[:n])
		if writeErr != nil || err != nil {
			s.teeDone = true
			s.stop()
			if writeErr == nil && err == io.EOF {
				s.cache.publish(s.ctx, s.fill)
			} else {
				s.cache.abort(s.fill)
			}
		}
	}
	return n, err
}

func (s *snapshotStream) Close() error {
	if s.fill != nil {
		s.stop()
		s.cache.abort(s.fill)
	}
	return s.body.Close()
}
