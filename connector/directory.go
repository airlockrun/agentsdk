package connector

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/airlockrun/agentsdk/connector/protocol"
)

const (
	defaultMaxReadBytes  = protocol.MaxInlineFileBytes
	defaultMaxWriteBytes = 64 << 30
	defaultListLimit     = 100
	maximumListLimit     = 1000
)

type LocalDirectoryOptions struct {
	MaxReadBytes  int64
	MaxWriteBytes int64
	HTTPClient    *http.Client
}

type LocalDirectoryProvider struct {
	path          string
	binding       *DirectorySetting
	rootMu        sync.Mutex
	mutation      chan struct{}
	stagingMu     sync.RWMutex
	staging       map[*stagedWrite]struct{}
	root          *os.Root
	maxReadBytes  int64
	maxWriteBytes int64
	http          *http.Client
	origins       map[string]bool
}

// LocalDirectory opens a confined local filesystem root. The returned value
// must be registered with a Directory definition and is closed by Runtime.
func LocalDirectory(rootPath string, options ...LocalDirectoryOptions) *LocalDirectoryProvider {
	if rootPath == "" {
		panic("connector: LocalDirectory requires a static absolute root; use BoundLocalDirectory for a configured root")
	}
	return newLocalDirectory(rootPath, nil, options)
}

// BoundLocalDirectory opens a confined local filesystem root whose path is
// supplied by an explicitly selected directory setting at runtime.
func BoundLocalDirectory(setting DirectorySetting, options ...LocalDirectoryOptions) *LocalDirectoryProvider {
	if setting.settings == nil || setting.field.kind != "directory" {
		panic("connector: BoundLocalDirectory requires a directory setting")
	}
	return newLocalDirectory("", &setting, options)
}

func newLocalDirectory(rootPath string, binding *DirectorySetting, options []LocalDirectoryOptions) *LocalDirectoryProvider {
	if len(options) > 1 {
		panic("connector: local directory accepts at most one options value")
	}
	if rootPath != "" && !pathIsAbsolute(rootPath) {
		panic("connector: LocalDirectory root must be absolute")
	}
	config := LocalDirectoryOptions{}
	if len(options) == 1 {
		config = options[0]
	}
	if config.MaxReadBytes == 0 {
		config.MaxReadBytes = defaultMaxReadBytes
	}
	if config.MaxWriteBytes == 0 {
		config.MaxWriteBytes = defaultMaxWriteBytes
	}
	if config.MaxReadBytes < 1 || config.MaxWriteBytes < 1 {
		panic("connector: LocalDirectory limits must be positive")
	}
	if config.HTTPClient == nil {
		config.HTTPClient = &http.Client{Timeout: 10 * time.Minute}
	}
	return &LocalDirectoryProvider{
		mutation: make(chan struct{}, 1),
		staging:  make(map[*stagedWrite]struct{}),
		path:     rootPath, binding: binding, maxReadBytes: config.MaxReadBytes,
		maxWriteBytes: config.MaxWriteBytes, http: config.HTTPClient, origins: make(map[string]bool),
	}
}

func (d *LocalDirectoryProvider) rebind(rootPath string) error {
	if rootPath != "" && !pathIsAbsolute(rootPath) {
		return errors.New("connector: local directory root must be absolute")
	}
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.path == rootPath {
		return nil
	}
	if d.root != nil {
		if err := d.root.Close(); err != nil {
			return err
		}
		d.root = nil
	}
	d.path = rootPath
	return nil
}

func (d *LocalDirectoryProvider) Close() error {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.root == nil {
		return nil
	}
	err := d.root.Close()
	d.root = nil
	return err
}

func (d *LocalDirectoryProvider) configured() bool {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	return d.path != ""
}

func (d *LocalDirectoryProvider) initialize() error {
	d.rootMu.Lock()
	defer d.rootMu.Unlock()
	if d.root != nil {
		return nil
	}
	if d.path == "" {
		return errors.New("connector: local directory path is not configured")
	}
	root, err := openLocalRoot(d.path)
	if err != nil {
		return fmt.Errorf("connector: open local directory: %w", err)
	}
	d.root = root
	return nil
}

func (d *LocalDirectoryProvider) setOrigins(values []string) {
	d.origins = make(map[string]bool, len(values))
	for _, value := range canonicalOrigins(values) {
		d.origins[value] = true
	}
}

// A staged file is private until publication. Its identity also protects
// aliases, without reserving any user-visible filename prefix.
type stagedWrite struct {
	parent     *os.Root
	parentInfo os.FileInfo
	name       string
	info       os.FileInfo
}

// Caller holds stagingMu for the lookup and the identity check.
func (d *LocalDirectoryProvider) staged(info os.FileInfo) bool {
	for stage := range d.staging {
		if os.SameFile(stage.info, info) {
			return true
		}
	}
	return false
}

// Mutations hold the mutation slot, so a new stage cannot appear between
// checking the target and modifying it. Follow aliases within the root.
func (d *LocalDirectoryProvider) checkTarget(name string) error {
	d.stagingMu.RLock()
	defer d.stagingMu.RUnlock()
	if len(d.staging) == 0 {
		return nil
	}
	info, err := d.root.Stat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if d.staged(info) {
		return os.ErrNotExist
	}
	if info.IsDir() {
		for stage := range d.staging {
			if os.SameFile(info, stage.parentInfo) {
				return errors.New("connector: directory contains an active write")
			}
		}
	}
	return nil
}

func (d *LocalDirectoryProvider) openVisible(name string, flags int) (*os.File, os.FileInfo, error) {
	d.stagingMu.RLock()
	defer d.stagingMu.RUnlock()
	file, err := d.root.OpenFile(name, flags|rangeOpenFlags, 0o600)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err == nil && d.staged(info) {
		err = os.ErrNotExist
	}
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, info, nil
}

func (d *LocalDirectoryProvider) Stat(relative string) (protocol.DirectoryEntry, error) {
	if err := d.initialize(); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	name, err := cleanRelative(relative, true)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	d.stagingMu.RLock()
	defer d.stagingMu.RUnlock()
	info, err := d.root.Stat(name)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if d.staged(info) {
		return protocol.DirectoryEntry{}, os.ErrNotExist
	}
	return directoryEntry(relative, info), nil
}

func (d *LocalDirectoryProvider) List(relative, cursor string, limit int) (protocol.DirectoryListResponse, error) {
	return d.list(context.Background(), relative, cursor, limit)
}

func (d *LocalDirectoryProvider) list(ctx context.Context, relative, cursor string, limit int) (protocol.DirectoryListResponse, error) {
	if err := d.initialize(); err != nil {
		return protocol.DirectoryListResponse{}, err
	}
	name, err := cleanRelative(relative, true)
	if err != nil {
		return protocol.DirectoryListResponse{}, err
	}
	if limit == 0 {
		limit = defaultListLimit
	}
	if limit < 1 || limit > maximumListLimit {
		return protocol.DirectoryListResponse{}, fmt.Errorf("connector: list limit must be between 1 and %d", maximumListLimit)
	}
	file, _, err := d.openVisible(name, os.O_RDONLY)
	if err != nil {
		return protocol.DirectoryListResponse{}, err
	}
	defer file.Close()
	d.stagingMu.RLock()
	defer d.stagingMu.RUnlock()
	scanLimit := protocol.MaxDirectoryScanEntries + len(d.staging) + 1
	entries, err := file.ReadDir(scanLimit)
	if err != nil && !errors.Is(err, io.EOF) {
		return protocol.DirectoryListResponse{}, err
	}
	if len(entries) == scanLimit {
		return protocol.DirectoryListResponse{}, fmt.Errorf("connector: directory scan exceeds %d entries", protocol.MaxDirectoryScanEntries)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	result := protocol.DirectoryListResponse{Entries: make([]protocol.DirectoryEntry, 0, limit)}
	visible := len(entries)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return protocol.DirectoryListResponse{}, err
		}
		entryPath := path.Join(name, entry.Name())
		if len(d.staging) != 0 && (visible > protocol.MaxDirectoryScanEntries || entry.Name() > cursor) {
			info, err := d.root.Stat(entryPath)
			if err != nil && entry.Type()&os.ModeSymlink == 0 {
				return protocol.DirectoryListResponse{}, err
			}
			if err == nil && d.staged(info) {
				visible--
				continue
			}
		}
		if entry.Name() <= cursor {
			continue
		}
		if len(result.Entries) == limit {
			result.NextCursor = result.Entries[limit-1].Name
			if visible <= protocol.MaxDirectoryScanEntries {
				break
			}
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return protocol.DirectoryListResponse{}, err
		}
		result.Entries = append(result.Entries, directoryEntry(entryPath, info))
	}
	if visible > protocol.MaxDirectoryScanEntries {
		return protocol.DirectoryListResponse{}, fmt.Errorf("connector: directory scan exceeds %d entries", protocol.MaxDirectoryScanEntries)
	}
	return result, nil
}

func (d *LocalDirectoryProvider) Read(relative string, offset, length int64) (protocol.DirectoryReadResponse, error) {
	if err := d.initialize(); err != nil {
		return protocol.DirectoryReadResponse{}, err
	}
	name, err := cleanRelative(relative, false)
	if err != nil {
		return protocol.DirectoryReadResponse{}, err
	}
	if offset < 0 || length < 0 {
		return protocol.DirectoryReadResponse{}, errors.New("connector: read offset and length cannot be negative")
	}
	file, info, err := d.openVisible(name, os.O_RDONLY)
	if err != nil {
		return protocol.DirectoryReadResponse{}, err
	}
	defer file.Close()
	if !info.Mode().IsRegular() {
		return protocol.DirectoryReadResponse{}, errors.New("connector: read requires a regular file")
	}
	if offset > info.Size() {
		return protocol.DirectoryReadResponse{}, errors.New("connector: read offset exceeds file size")
	}
	remaining := info.Size() - offset
	if length == 0 || length > remaining {
		length = remaining
	}
	if length > d.maxReadBytes {
		return protocol.DirectoryReadResponse{}, fmt.Errorf("connector: read exceeds %d bytes", d.maxReadBytes)
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return protocol.DirectoryReadResponse{}, err
	}
	body, err := io.ReadAll(io.LimitReader(file, length))
	if err != nil {
		return protocol.DirectoryReadResponse{}, err
	}
	return protocol.DirectoryReadResponse{Entry: directoryEntry(name, info), Data: body}, nil
}

func mutationError(ctx context.Context) error {
	if deadline, ok := ctx.Deadline(); ok {
		return checkExecutionDeadline(ctx, deadline)
	}
	return ctx.Err()
}

func (d *LocalDirectoryProvider) lockMutation(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case d.mutation <- struct{}{}:
		// Cancellation and an available slot can become ready together.
		if err := mutationError(ctx); err != nil {
			d.unlockMutation()
			return err
		}
		return nil
	}
}

func (d *LocalDirectoryProvider) unlockMutation() { <-d.mutation }

// Write atomically creates or replaces a file. Offset and append writes modify
// a regular file in place and may leave partial changes on failure.
func (d *LocalDirectoryProvider) Write(request protocol.DirectoryWriteRequest) (protocol.DirectoryEntry, error) {
	return d.write(context.Background(), request)
}

func (d *LocalDirectoryProvider) write(ctx context.Context, request protocol.DirectoryWriteRequest) (protocol.DirectoryEntry, error) {
	if err := request.ValidateMode(); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if err := d.initialize(); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	size := int64(len(request.Data))
	if size > d.maxWriteBytes {
		return protocol.DirectoryEntry{}, fmt.Errorf("connector: write exceeds %d bytes", d.maxWriteBytes)
	}
	if request.Offset == nil && !request.Append {
		return d.atomicWrite(ctx, request.Path, bytes.NewReader(request.Data), size, size, "", request.Overwrite)
	}
	return d.writeRange(ctx, request)
}

func (d *LocalDirectoryProvider) writeRange(ctx context.Context, request protocol.DirectoryWriteRequest) (_ protocol.DirectoryEntry, err error) {
	name, err := cleanRelative(request.Path, false)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if err := d.lockMutation(ctx); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	defer d.unlockMutation()
	if err := d.checkTarget(name); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	flags := os.O_WRONLY
	if request.Append {
		flags |= os.O_APPEND
	}
	// Reject symlinks and special files, then verify the opened descriptor too.
	info, err := d.root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if request.Offset != nil && *request.Offset != 0 {
			return protocol.DirectoryEntry{}, errors.New("connector: write offset exceeds file size")
		}
		if err := mutationError(ctx); err != nil {
			return protocol.DirectoryEntry{}, err
		}
		if err := d.root.MkdirAll(path.Dir(name), 0o700); err != nil {
			return protocol.DirectoryEntry{}, err
		}
		flags |= os.O_CREATE | os.O_EXCL
	case err != nil:
		return protocol.DirectoryEntry{}, err
	case !info.Mode().IsRegular():
		return protocol.DirectoryEntry{}, errors.New("connector: range write requires a regular file")
	}
	if err := mutationError(ctx); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	file, info, err := d.openRangeFile(name, flags)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	offset := info.Size()
	if request.Offset != nil {
		offset = *request.Offset
		if offset > info.Size() {
			return protocol.DirectoryEntry{}, errors.New("connector: write offset exceeds file size")
		}
	}
	if info.Size() > d.maxWriteBytes || offset > d.maxWriteBytes-int64(len(request.Data)) {
		return protocol.DirectoryEntry{}, fmt.Errorf("connector: write exceeds %d bytes", d.maxWriteBytes)
	}
	if err := mutationError(ctx); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if request.Append {
		_, err = file.Write(request.Data)
	} else {
		_, err = file.WriteAt(request.Data, offset)
	}
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if err := file.Sync(); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	info, err = file.Stat()
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	return directoryEntry(name, info), nil
}

func (d *LocalDirectoryProvider) openRangeFile(name string, flags int) (*os.File, os.FileInfo, error) {
	file, info, err := d.openVisible(name, flags)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.Join(errors.New("connector: range write requires a regular file"), file.Close())
	}
	return file, info, nil
}

func (d *LocalDirectoryProvider) Delete(relative string) error {
	return d.delete(context.Background(), relative)
}

func (d *LocalDirectoryProvider) delete(ctx context.Context, relative string) error {
	if err := d.initialize(); err != nil {
		return err
	}
	name, err := cleanRelative(relative, false)
	if err != nil {
		return err
	}
	if err := d.lockMutation(ctx); err != nil {
		return err
	}
	defer d.unlockMutation()
	if err := d.checkTarget(name); err != nil {
		return err
	}
	info, err := d.root.Lstat(name)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("connector: delete does not remove directories")
	}
	if err := mutationError(ctx); err != nil {
		return err
	}
	return d.root.Remove(name)
}

func (d *LocalDirectoryProvider) Move(from, to string, overwrite bool) error {
	return d.move(context.Background(), from, to, overwrite)
}

func (d *LocalDirectoryProvider) move(ctx context.Context, from, to string, overwrite bool) error {
	if err := d.initialize(); err != nil {
		return err
	}
	source, err := cleanRelative(from, false)
	if err != nil {
		return err
	}
	destination, err := cleanRelative(to, false)
	if err != nil {
		return err
	}
	if err := d.lockMutation(ctx); err != nil {
		return err
	}
	defer d.unlockMutation()
	if err := d.checkTarget(source); err != nil {
		return err
	}
	if err := d.checkTarget(destination); err != nil {
		return err
	}
	if err := mutationError(ctx); err != nil {
		return err
	}
	if err := d.root.MkdirAll(path.Dir(destination), 0o700); err != nil {
		return err
	}
	if !overwrite {
		info, err := d.root.Lstat(source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("connector: non-overwriting move requires a regular file")
		}
		if err := mutationError(ctx); err != nil {
			return err
		}
		if err := d.root.Link(source, destination); err != nil {
			return err
		}
		if err := d.root.Remove(source); err != nil {
			_ = d.root.Remove(destination)
			return err
		}
		return nil
	}
	if err := mutationError(ctx); err != nil {
		return err
	}
	return d.root.Rename(source, destination)
}

func (d *LocalDirectoryProvider) Import(ctx context.Context, request protocol.DirectoryImportRequest) (protocol.DirectoryEntry, error) {
	if err := d.initialize(); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if err := d.validateGrant(request.Grant); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodGet, request.Grant.URL, nil)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	for name, value := range request.Grant.Headers {
		httpRequest.Header.Set(name, value)
	}
	response, err := d.transferClient().Do(httpRequest)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return protocol.DirectoryEntry{}, fmt.Errorf("connector: import returned HTTP %d", response.StatusCode)
	}
	maximum := min(request.Grant.MaximumSize, d.maxWriteBytes)
	return d.atomicWrite(ctx, request.Path, response.Body, maximum, request.Grant.ExpectedSize, request.Grant.ExpectedSHA256, request.Overwrite)
}

func (d *LocalDirectoryProvider) Export(ctx context.Context, request protocol.DirectoryExportRequest) (protocol.DirectoryExportResponse, error) {
	return d.export(ctx, request, func(_, _ int64) error { return ctx.Err() })
}

// Keep a full batch of 32 exports below the host's 480 nonterminal outbox
// slots, including the initial, first acknowledged and last acknowledged counts.
const maxExportProgressEvents = 14

var exportBasePath = regexp.MustCompile(`^/api/hosts/v1/connector-exports/[A-Za-z0-9_-]+/parts/$`)

const uploadTokenHeader = "X-Airlock-Upload-Token"

// A transport can return a response while it still owns the request body.
// Serialize Close with reads so an early response cannot leave a writer using
// the file or digest after export returns.
type exportPartBody struct {
	mu        sync.Mutex
	reader    io.Reader
	remaining int64
	sent      chan struct{}
}

func (b *exportPartBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reader == nil || b.remaining == 0 {
		return 0, io.EOF
	}
	n, err := b.reader.Read(p)
	b.remaining -= int64(n)
	if b.remaining == 0 {
		close(b.sent)
	}
	return n, err
}

func (b *exportPartBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reader = nil
	return nil
}

func putExportPart(client *http.Client, req *http.Request, number int, cancel context.CancelCauseFunc) error {
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// The status is definitive. Cancel both PUTs before closing a response
		// whose body may never finish.
		err := fmt.Errorf("connector: export part %d returned HTTP %d", number, response.StatusCode)
		cancel(err)
		response.Body.Close()
		return err
	}
	_, readErr := io.Copy(io.Discard, response.Body)
	return errors.Join(readErr, response.Body.Close())
}

func (d *LocalDirectoryProvider) export(ctx context.Context, request protocol.DirectoryExportRequest, report func(int64, int64) error) (_ protocol.DirectoryExportResponse, err error) {
	if err := d.initialize(); err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	if err := d.validateGrant(request.Grant); err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	base, err := url.Parse(request.Grant.URL)
	if err != nil || !exportBasePath.MatchString(base.Path) || request.Grant.URL != originOf(base)+base.Path {
		return protocol.DirectoryExportResponse{}, errors.New("connector: invalid export parts base URL")
	}
	token := request.Grant.Headers[uploadTokenHeader]
	if len(request.Grant.Headers) != 1 || token == "" || strings.IndexFunc(token, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
		return protocol.DirectoryExportResponse{}, errors.New("connector: invalid export upload token header")
	}
	name, err := cleanRelative(request.Path, false)
	if err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	file, info, err := d.openVisible(name, os.O_RDONLY)
	if err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	defer file.Close()
	if !info.Mode().IsRegular() {
		return protocol.DirectoryExportResponse{}, errors.New("connector: export requires a regular file")
	}
	if request.Grant.MaximumSize > 0 && info.Size() > request.Grant.MaximumSize {
		return protocol.DirectoryExportResponse{}, errors.New("connector: export exceeds grant maximum size")
	}
	if request.PartSize < 1 {
		return protocol.DirectoryExportResponse{}, errors.New("connector: export requires a positive part size")
	}
	if request.PartSize > protocol.MaxTransferPartBytes {
		return protocol.DirectoryExportResponse{}, fmt.Errorf("connector: export part size exceeds %d bytes", protocol.MaxTransferPartBytes)
	}
	if info.Size() > request.PartSize*protocol.MaxTransferParts {
		return protocol.DirectoryExportResponse{}, fmt.Errorf("connector: export has more than %d parts", protocol.MaxTransferParts)
	}
	hasher := sha256.New()
	result := protocol.DirectoryExportResponse{Size: info.Size()}
	if err := ctx.Err(); err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	if err := report(0, result.Size); err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	var offset, reported int64
	// Flush a partial batch on failure without retrying a failed event write.
	defer func() {
		if offset != reported && ctx.Err() == nil {
			err = errors.Join(err, report(offset, result.Size))
		}
	}()
	const intervals = maxExportProgressEvents - 2
	remainingParts := (result.Size - 1) / request.PartSize
	stride := max(int64(1), (remainingParts+intervals-1)/intervals)
	var lastReport time.Time
	client := d.transferClient()
	uploads, cancel := context.WithCancelCause(ctx)
	var workers sync.WaitGroup
	defer func() {
		cancel(nil)
		workers.Wait()
	}()
	// Only the latest body can still be writing the digest. Drain responses in
	// part order even when the second response arrives first.
	var sent int64
	var writing <-chan struct{}
	var pending []chan error
	for offset < result.Size {
		if cause := context.Cause(uploads); cause != nil {
			return protocol.DirectoryExportResponse{}, cause
		}
		if writing == nil && sent < result.Size && len(pending) < 2 {
			number := int(sent/request.PartSize) + 1
			partSize := min(request.PartSize, result.Size-sent)
			body := &exportPartBody{reader: io.TeeReader(io.NewSectionReader(file, sent, partSize), hasher), remaining: partSize, sent: make(chan struct{})}
			req, err := http.NewRequestWithContext(uploads, http.MethodPut, request.Grant.URL+strconv.Itoa(number), body)
			if err != nil {
				return protocol.DirectoryExportResponse{}, err
			}
			req.ContentLength = partSize
			req.Header.Set(uploadTokenHeader, token)
			done := make(chan error, 1)
			pending = append(pending, done)
			writing = body.sent
			workers.Go(func() {
				err := putExportPart(client, req, number, cancel)
				body.Close()
				if err == nil && body.remaining != 0 {
					err = io.ErrUnexpectedEOF
				}
				if err != nil {
					cancel(err)
				}
				done <- err
			})
		}
		select {
		case <-writing:
			sent += min(request.PartSize, result.Size-sent)
			writing = nil
			continue
		case <-uploads.Done():
			return protocol.DirectoryExportResponse{}, context.Cause(uploads)
		case err := <-pending[0]:
			if err != nil {
				return protocol.DirectoryExportResponse{}, context.Cause(uploads)
			}
			pending = pending[1:]
			if len(pending) == 0 && writing != nil {
				// The response won the select against its closed body signal.
				sent += min(request.PartSize, result.Size-sent)
				writing = nil
			}
		}
		offset += min(request.PartSize, result.Size-offset)
		if err := ctx.Err(); err != nil {
			return protocol.DirectoryExportResponse{}, err
		}
		batchReady := (offset-reported)/request.PartSize >= stride && (stride == 1 || time.Since(lastReport) >= time.Second)
		if reported == 0 || offset == result.Size || batchReady {
			reported = offset
			if err := report(offset, result.Size); err != nil {
				return protocol.DirectoryExportResponse{}, err
			}
			lastReport = time.Now()
		}
	}
	if err := ctx.Err(); err != nil {
		return protocol.DirectoryExportResponse{}, err
	}
	result.SHA256 = hex.EncodeToString(hasher.Sum(nil))
	if request.Grant.ExpectedSHA256 != "" && !strings.EqualFold(request.Grant.ExpectedSHA256, result.SHA256) {
		return protocol.DirectoryExportResponse{}, errors.New("connector: exported file checksum mismatch")
	}
	return result, nil
}

func (d *LocalDirectoryProvider) beginStage(ctx context.Context, name string) (*stagedWrite, *os.File, error) {
	if err := d.lockMutation(ctx); err != nil {
		return nil, nil, err
	}
	defer d.unlockMutation()
	if err := d.checkTarget(name); err != nil {
		return nil, nil, err
	}
	if err := mutationError(ctx); err != nil {
		return nil, nil, err
	}
	if err := d.root.MkdirAll(path.Dir(name), 0o700); err != nil {
		return nil, nil, err
	}
	// Pin the parent so a concurrent directory move cannot redirect cleanup.
	parent, err := d.root.OpenRoot(path.Dir(name))
	if err != nil {
		return nil, nil, err
	}
	parentInfo, err := parent.Stat(".")
	if err != nil {
		parent.Close()
		return nil, nil, err
	}
	stage := &stagedWrite{parent: parent, parentInfo: parentInfo, name: ".airlock-" + randomSuffix()}
	d.stagingMu.Lock()
	defer d.stagingMu.Unlock()
	if err := mutationError(ctx); err != nil {
		parent.Close()
		return nil, nil, err
	}
	file, err := parent.OpenFile(stage.name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		parent.Close()
		return nil, nil, err
	}
	stage.info, err = file.Stat()
	if err != nil {
		return nil, nil, errors.Join(err, file.Close(), parent.Remove(stage.name), parent.Close())
	}
	d.staging[stage] = struct{}{}
	return stage, file, nil
}

func (d *LocalDirectoryProvider) discardStage(stage *stagedWrite) error {
	d.stagingMu.Lock()
	defer d.stagingMu.Unlock()
	defer delete(d.staging, stage)
	info, err := stage.parent.Lstat(stage.name)
	if err == nil && os.SameFile(info, stage.info) {
		err = stage.parent.Remove(stage.name)
	}
	return errors.Join(err, stage.parent.Close())
}

func (d *LocalDirectoryProvider) atomicWrite(ctx context.Context, relative string, reader io.Reader, maximum, expectedSize int64, expectedHash string, overwrite bool) (_ protocol.DirectoryEntry, err error) {
	name, err := cleanRelative(relative, false)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	stage, file, err := d.beginStage(ctx, name)
	if err != nil {
		return protocol.DirectoryEntry{}, err
	}
	defer func() {
		if stage != nil {
			err = errors.Join(err, d.discardStage(stage))
		}
	}()
	hasher := sha256.New()
	if maximum < math.MaxInt64 {
		reader = io.LimitReader(reader, maximum+1)
	}
	written, copyErr := io.Copy(io.MultiWriter(file, hasher), reader)
	syncErr := file.Sync()
	closeErr := file.Close()
	if copyErr != nil {
		return protocol.DirectoryEntry{}, copyErr
	}
	if written > maximum {
		return protocol.DirectoryEntry{}, fmt.Errorf("connector: write exceeds %d bytes", maximum)
	}
	if expectedSize > 0 && written != expectedSize {
		return protocol.DirectoryEntry{}, errors.New("connector: imported file size mismatch")
	}
	if syncErr != nil {
		return protocol.DirectoryEntry{}, syncErr
	}
	if closeErr != nil {
		return protocol.DirectoryEntry{}, closeErr
	}
	if expectedHash != "" && !strings.EqualFold(expectedHash, hex.EncodeToString(hasher.Sum(nil))) {
		return protocol.DirectoryEntry{}, errors.New("connector: imported file checksum mismatch")
	}
	// Recheck both identities after streaming outside the mutation slot.
	if err := d.lockMutation(ctx); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	defer d.unlockMutation()
	if err := d.checkTarget(name); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	d.stagingMu.Lock()
	defer d.stagingMu.Unlock()
	parentInfo, err := d.root.Stat(path.Dir(name))
	if err != nil || !os.SameFile(parentInfo, stage.parentInfo) {
		return protocol.DirectoryEntry{}, errors.New("connector: destination directory changed during write")
	}
	info, err := stage.parent.Lstat(stage.name)
	if err != nil || !os.SameFile(info, stage.info) || info.Size() != written {
		return protocol.DirectoryEntry{}, errors.New("connector: staging file changed during write")
	}
	if err := mutationError(ctx); err != nil {
		return protocol.DirectoryEntry{}, err
	}
	if overwrite {
		if err := stage.parent.Rename(stage.name, path.Base(name)); err != nil {
			return protocol.DirectoryEntry{}, err
		}
	} else {
		if err := stage.parent.Link(stage.name, path.Base(name)); err != nil {
			return protocol.DirectoryEntry{}, err
		}
		if err := stage.parent.Remove(stage.name); err != nil {
			return protocol.DirectoryEntry{}, err
		}
	}
	delete(d.staging, stage)
	err = stage.parent.Close()
	stage = nil
	info, statErr := d.root.Stat(name)
	if err != nil || statErr != nil {
		return protocol.DirectoryEntry{}, errors.Join(err, statErr)
	}
	return directoryEntry(name, info), nil
}

func (d *LocalDirectoryProvider) validateGrant(grant protocol.TransferGrant) error {
	if !grant.ExpiresAt.After(time.Now()) {
		return errors.New("connector: transfer grant is expired")
	}
	if grant.MaximumSize < 1 || grant.ExpectedSize < 0 || (grant.ExpectedSize > 0 && grant.ExpectedSize > grant.MaximumSize) {
		return errors.New("connector: transfer grant has invalid size limits")
	}
	if grant.ExpectedSHA256 != "" {
		decoded, err := hex.DecodeString(grant.ExpectedSHA256)
		if err != nil || len(decoded) != sha256.Size || grant.ExpectedSHA256 != strings.ToLower(grant.ExpectedSHA256) {
			return errors.New("connector: transfer grant has an invalid SHA-256 checksum")
		}
	}
	if len(grant.Headers) > 64 {
		return errors.New("connector: transfer grant has too many headers")
	}
	for name, value := range grant.Headers {
		if len(name) > 256 || len(value) > 8192 || strings.EqualFold(name, "Authorization") || strings.EqualFold(name, "Cookie") {
			return fmt.Errorf("connector: transfer grant header %q is not allowed", name)
		}
	}
	return d.validateURL(grant.URL)
}

func (d *LocalDirectoryProvider) validateURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.Host == "" || parsed.Scheme != "https" {
		return errors.New("connector: transfer URL must be an absolute HTTPS URL without user information")
	}
	origin := strings.ToLower(parsed.Scheme) + "://" + strings.ToLower(parsed.Host)
	if !d.origins[origin] {
		return fmt.Errorf("connector: transfer origin %q was not approved by the host", origin)
	}
	return nil
}

func (d *LocalDirectoryProvider) transferClient() *http.Client {
	copy := *d.http
	previous := copy.CheckRedirect
	copy.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("connector: stopped after 10 transfer redirects")
		}
		if err := d.validateURL(request.URL.String()); err != nil {
			return err
		}
		if len(via) > 0 && originOf(via[0].URL) != originOf(request.URL) {
			return errors.New("connector: cross-origin transfer redirect rejected")
		}
		if len(via) > 0 && request.Method != via[0].Method {
			return errors.New("connector: transfer redirect changed HTTP method")
		}
		if previous != nil {
			return previous(request, via)
		}
		return nil
	}
	return &copy
}

func originOf(value *url.URL) string {
	return strings.ToLower(value.Scheme) + "://" + strings.ToLower(value.Host)
}

func cleanRelative(value string, allowRoot bool) (string, error) {
	if value == "" && allowRoot {
		return ".", nil
	}
	if value == "" || strings.ContainsRune(value, '\x00') || strings.Contains(value, "\\") || path.IsAbs(value) {
		return "", errors.New("connector: path must be a non-empty canonical relative path")
	}
	clean := path.Clean(value)
	if clean != value || clean == ".." || strings.HasPrefix(clean, "../") || (!allowRoot && clean == ".") {
		return "", errors.New("connector: path must be a canonical relative path without traversal")
	}
	return clean, nil
}

func directoryEntry(name string, info os.FileInfo) protocol.DirectoryEntry {
	contentType := ""
	if !info.IsDir() {
		contentType = mime.TypeByExtension(path.Ext(info.Name()))
	}
	return protocol.DirectoryEntry{
		Path: name, Name: info.Name(), Size: info.Size(), Mode: uint32(info.Mode().Perm()),
		Directory: info.IsDir(), ContentType: contentType, ModifiedAt: info.ModTime().UTC(),
	}
}

func randomSuffix() string {
	var value [12]byte
	if _, err := rand.Read(value[:]); err != nil {
		panic("connector: random temporary name: " + err.Error())
	}
	return hex.EncodeToString(value[:])
}
