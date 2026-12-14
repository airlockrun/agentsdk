package agentsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/airlockrun/agentsdk/internal/testcaller"
	"github.com/airlockrun/agentsdk/wire"
)

// reservedTmpPath is the framework-owned scratch directory used by run_js
// output truncation and media generation. Builders may RegisterDirectory
// at this path — the register helper preserves the framework caps but
// allows a custom Description.
const reservedTmpPath = "tmp"

// ErrNotFound is returned by ResolveFilePath for both an undeclared directory
// and denied caller access, and by storage methods when a file is absent. The
// untrusted resolution cases are deliberately indistinguishable so path
// guessing leaks no declaration information.
var ErrNotFound = errors.New("agentsdk: file not found")

// ErrInvalidPath is returned for paths that fail normalization (missing
// leading '/', empty segments, '..' segments, etc.).
var ErrInvalidPath = errors.New("agentsdk: invalid path")

// ErrDirectoryNotRegistered is returned by trusted storage methods when a path
// does not belong to a directory declared with RegisterDirectory.
var ErrDirectoryNotRegistered = errors.New("agentsdk: storage directory not registered")

const directoryNotRegisteredMessage = "does not belong to a registered directory"

// --- Caller plumbing ---

// callScope carries the access level of whoever triggered the current
// dispatch. Framework dispatch sites (tool Execute, VM bindings, jobs,
// webhook, route, subdomain proxy) inject one onto ctx via withCallScope.
// Builder Go code that constructs paths itself does NOT need to set a
// caller — it calls the trusted file API directly (OpenFile/ReadFile/
// WriteFile/StatFile/ListDir/DeleteFile) which bypasses caller policy in
// ResolveFilePath but still requires a registered directory.
type callScope struct {
	Access Access
	UserID string // optional, for audit
	RunID  string // optional, for audit
}

type callScopeCtxKey struct{}

// withCallScope attaches an access projection to ctx. Used by the framework when
// dispatching into untrusted territory (LLM-driven VM, public HTTP).
func withCallScope(ctx context.Context, c callScope) context.Context {
	return context.WithValue(ctx, callScopeCtxKey{}, c)
}

// callScopeFromContext returns the access projection attached to ctx, defaulting to
// AccessPublic when none is set. This is the fail-closed default:
// forgetting to tag ctx denies access to anything user-or-above.
func callScopeFromContext(ctx context.Context) callScope {
	if v, ok := ctx.Value(callScopeCtxKey{}).(callScope); ok {
		if v.Access == "" {
			v.Access = AccessPublic
		}
		return v
	}
	if r := runFromContext(ctx); r != nil {
		access := r.callerAccess
		if access == "" {
			access = AccessPublic
		}
		return callScope{Access: access, UserID: r.userID, RunID: r.id}
	}
	if l := lazyRunFromContext(ctx); l != nil {
		access := l.callerAccess
		if access == "" {
			access = AccessPublic
		}
		return callScope{Access: access, UserID: l.userID}
	}
	if test, ok := testcaller.FromContext(ctx); ok {
		user, _ := callerFromWire(test).User()
		return callScope{Access: Access(test.Access), UserID: user.ID}
	}
	return callScope{Access: AccessPublic}
}

// --- Path normalization ---

// normalizePath enforces the storage-path conventions:
//   - no leading '/' (paths are S3-style: "uploads/x.csv", not
//     "/uploads/x.csv"). Leading slash is a hard error so the LLM and
//     builders converge on one form.
//   - no trailing '/' (canonical form has none)
//   - no empty segment ('//')
//   - no '.' or '..' segment
//   - non-empty
//
// Returns the canonical path or ErrInvalidPath.
func normalizePath(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("%w: path is empty", ErrInvalidPath)
	}
	if p[0] == '/' {
		return "", fmt.Errorf("%w: must be slashless (S3-style); got %q with leading '/'", ErrInvalidPath, p)
	}
	// Strip trailing slash.
	if p[len(p)-1] == '/' {
		p = p[:len(p)-1]
	}
	if p == "" {
		return "", fmt.Errorf("%w: path is empty after trimming '/'", ErrInvalidPath)
	}
	if !utf8.ValidString(p) || strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return "", fmt.Errorf("%w: path contains invalid characters", ErrInvalidPath)
	}
	// Walk segments, reject empty (//), '.', '..', and control characters.
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			return "", fmt.Errorf("%w: empty segment ('//' in path)", ErrInvalidPath)
		}
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: '%s' segments are not allowed", ErrInvalidPath, seg)
		}
		for _, r := range seg {
			if r < 0x20 || r == 0x7f {
				return "", fmt.Errorf("%w: path contains control characters", ErrInvalidPath)
			}
		}
	}
	return p, nil
}

// pathHasPrefix reports whether `p` lies under directory `dir`. Both must
// be canonical (slashless, no trailing slash). A directory is its own
// prefix only at directory granularity: dir="reports" matches p="reports/x"
// but NOT p="reportsx" — the segment boundary matters.
func pathHasPrefix(p, dir string) bool {
	if p == dir {
		return true
	}
	if !strings.HasPrefix(p, dir) {
		return false
	}
	return p[len(dir)] == '/'
}

// --- Directory lookup ---

// lookupDirectory finds the registered directory whose path is the
// longest prefix of `p` (post-normalization). Returns nil if no
// directory covers `p`. Caller must have already normalized `p`.
func (a *Agent) lookupDirectory(p string) *directory {
	var best *directory
	for _, d := range a.directories {
		if !pathHasPrefix(p, d.Path) {
			continue
		}
		if best == nil || len(d.Path) > len(best.Path) {
			best = d
		}
	}
	return best
}

func (a *Agent) requireRegisteredStoragePath(path string, directoryAllowed bool) (string, error) {
	canon, err := normalizePath(path)
	if err != nil {
		return "", err
	}
	d := a.lookupDirectory(canon)
	if d == nil {
		return "", fmt.Errorf("%w: storage path %q %s", ErrDirectoryNotRegistered, canon, directoryNotRegisteredMessage)
	}
	if !directoryAllowed && canon == d.Path {
		return "", fmt.Errorf("%w: storage path %q must include a filename", ErrInvalidPath, canon)
	}
	return canon, nil
}

func dirCap(d *directory, op FileOperation) (Access, bool) {
	switch op {
	case FileOperationRead:
		return d.Read, true
	case FileOperationList:
		return d.List, true
	case FileOperationWrite, FileOperationOverwrite, FileOperationDelete:
		return d.Write, true
	}
	return "", false
}

// hasPublicDirCap reports whether at least one registered directory grants
// AccessPublic for the given op. Used at VM bind time so file primitives
// (fileRead, fileWrite, fileList, etc.) appear in a public-caller's
// runtime only when there's actually some directory they could touch —
// keeps the public attack surface tight and avoids dangling bindings
// that would just throw on every ResolveFilePath.
func (a *Agent) hasPublicDirCap(op FileOperation) bool {
	for _, d := range a.directories {
		if cap, ok := dirCap(d, op); ok && cap == AccessPublic {
			return true
		}
	}
	return false
}

// --- Public access gate ---

// ResolveFilePath authorizes an untrusted path and returns the exact physical
// path that storage operations must use. Trusted Go storage methods bypass the
// caller policy but still require a matching registered directory.
func (a *Agent) ResolveFilePath(ctx context.Context, path string, op FileOperation) (FilePath, error) {
	if !a.runtimeAvailable() {
		return "", a.runtimeUnavailable("ResolveFilePath")
	}
	if _, ok := dirCap(&directory{}, op); !ok {
		return "", fmt.Errorf("agentsdk: unsupported file operation %q", op)
	}
	canon, err := normalizePath(path)
	if err != nil {
		return "", err
	}
	d := a.lookupDirectory(canon)
	if d == nil {
		return "", ErrNotFound
	}
	cap, _ := dirCap(d, op)
	caller := callScopeFromContext(ctx)
	if caller.Access == AccessAdmin && cap != AccessInternal && !runBoundFromContext(ctx) {
		return FilePath(canon), nil
	}
	if !accessSatisfies(caller.Access, cap) {
		return "", ErrNotFound
	}
	if d.Scope == ScopeNone {
		return FilePath(canon), nil
	}
	identity := fileIdentityFromContext(ctx)
	expected := identity.scopeSegment(d.Scope)
	if expected == "" {
		return "", ErrNotFound
	}
	if canon == d.Path {
		if op == FileOperationList {
			return FilePath(d.Path + "/" + expected), nil
		}
		if op == FileOperationWrite {
			return "", fmt.Errorf("%w: write path must include a filename", ErrInvalidPath)
		}
		return "", ErrNotFound
	}
	rest := canon[len(d.Path)+1:]
	segment, _, _ := strings.Cut(rest, "/")
	if segment == expected {
		return FilePath(canon), nil
	}
	if isScopeSegment(segment) {
		return "", ErrNotFound
	}
	if op == FileOperationWrite || op == FileOperationList {
		return FilePath(d.Path + "/" + expected + "/" + rest), nil
	}
	return "", ErrNotFound
}

func runBoundFromContext(ctx context.Context) bool {
	return runFromContext(ctx) != nil || lazyRunFromContext(ctx) != nil
}

func (a *Agent) resolveFilePath(ctx context.Context, path string, op FileOperation) (string, error) {
	resolved, err := a.ResolveFilePath(ctx, path, op)
	return string(resolved), err
}

type fileIdentity struct {
	userID         string
	conversationID string
	runID          string
}

func fileIdentityFromContext(ctx context.Context) fileIdentity {
	if r := runFromContext(ctx); r != nil {
		return fileIdentity{userID: r.userID, conversationID: r.conversationID, runID: r.id}
	}
	if l := lazyRunFromContext(ctx); l != nil {
		identity := fileIdentity{userID: l.userID, conversationID: l.conversationID}
		if materialized := l.materialized(); materialized != nil {
			identity.runID = materialized.id
		}
		return identity
	}
	if test, ok := testcaller.FromContext(ctx); ok {
		user, _ := callerFromWire(test).User()
		return fileIdentity{userID: user.ID}
	}
	return fileIdentity{}
}

func (i fileIdentity) scopeSegment(scope DirectoryScope) string {
	switch scope {
	case ScopeUser:
		if i.userID != "" {
			return "user-" + i.userID
		}
	case ScopeConversation:
		if i.conversationID != "" {
			return "conv-" + i.conversationID
		}
	case ScopeRun:
		if i.runID != "" {
			return "run-" + i.runID
		}
	}
	return ""
}

func isScopeSegment(segment string) bool {
	return strings.HasPrefix(segment, "user-") || strings.HasPrefix(segment, "conv-") || strings.HasPrefix(segment, "run-")
}

// --- Trusted Go file API ---

// OpenFile streams a file. The returned ReadCloser must be closed by the
// caller. Trusted: no caller access check. The path must belong to a registered
// directory. Used by builder Go code that constructs paths itself.
func (a *Agent) OpenFile(ctx context.Context, path string) (io.ReadCloser, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("OpenFile")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return nil, err
	}
	return a.openFileRaw(ctx, canon)
}

// OpenFileRange streams the inclusive byte range [start, end] of a file
// (HTTP Range semantics). The returned ReadCloser must be closed by the
// caller. Trusted: no caller access check; registration is required.
func (a *Agent) OpenFileRange(ctx context.Context, path string, start, end int64) (io.ReadCloser, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("OpenFileRange")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return nil, err
	}
	return a.openFileRangeRaw(ctx, canon, start, end)
}

// ReadRange reads the inclusive byte range [start, end] of a file fully into
// memory. Trusted: no caller access check; registration is required.
func (a *Agent) ReadRange(ctx context.Context, path string, start, end int64) ([]byte, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("ReadRange")
	}
	rc, err := a.OpenFileRange(ctx, path, start, end)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// ReadFile reads a file fully into memory. For very large files prefer
// OpenFile + io.Copy. Trusted: no caller access check; registration is required.
func (a *Agent) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("ReadFile")
	}
	rc, err := a.OpenFile(ctx, path)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

// WriteFile streams data with the given content type without requiring its size
// or seeking. It does not close data. Returns the resulting
// FileInfo (path/filename/contentType/size/lastModified). Trusted: no
// caller access check. The path must belong to a registered directory.
func (a *Agent) WriteFile(ctx context.Context, path string, data io.Reader, contentType string) (FileInfo, error) {
	if !a.runtimeAvailable() {
		return FileInfo{}, a.runtimeUnavailable("WriteFile")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return FileInfo{}, err
	}
	n, err := a.writeFileRaw(ctx, canon, data, contentType, "")
	if err != nil {
		return FileInfo{}, err
	}
	return FileInfo{
		Path:         FilePath(canon),
		Filename:     pathBase(canon),
		ContentType:  contentType,
		Size:         n,
		LastModified: time.Now(),
	}, nil
}

// PathInfo describes a canonical app-relative path. Directories have zero size.
// LastModified is the catalog entry timestamp, or zero for a virtual root.
type PathInfo = wire.StoragePathInfo

// storagePathAbsentError retains the HTTP failure for aggregate listings.
type storagePathAbsentError struct{ error }

// StatPath returns metadata for a registered file or directory without listing
// its contents. An absent path in an authorized directory returns ErrNotFound.
func (a *Agent) StatPath(ctx context.Context, path string) (PathInfo, error) {
	if !a.runtimeAvailable() {
		return PathInfo{}, a.runtimeUnavailable("StatPath")
	}
	canon, err := a.requireRegisteredStoragePath(path, true)
	if err != nil {
		return PathInfo{}, err
	}
	var info PathInfo
	err = a.client.doJSON(ctx, "POST", "/api/agent/storage/stat", wire.StorageStatPathRequest{Path: canon}, &info)
	if _, absent := err.(*storagePathAbsentError); absent {
		return PathInfo{}, ErrNotFound
	}
	if err != nil {
		return PathInfo{}, err
	}
	if info.Path != canon {
		return PathInfo{}, fmt.Errorf("agentsdk: StatPath %q: unexpected response path %q", canon, info.Path)
	}
	return info, nil
}

// StatFile returns metadata for a file. Trusted: no caller access check;
// registration is required.
func (a *Agent) StatFile(ctx context.Context, path string) (FileInfo, error) {
	if !a.runtimeAvailable() {
		return FileInfo{}, a.runtimeUnavailable("StatFile")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return FileInfo{}, err
	}
	return a.statFileRaw(ctx, canon)
}

// FileRef identifies a stable logical file and its current immutable content.
// ContentID is the optimistic fence used by content and index mutations.
type FileRef = wire.StorageFileRef

// StatFileRef returns the stable reference for an app-owned file.
func (a *Agent) StatFileRef(ctx context.Context, path string) (FileRef, error) {
	if !a.runtimeAvailable() {
		return FileRef{}, a.runtimeUnavailable("StatFileRef")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return FileRef{}, err
	}
	var ref FileRef
	err = a.client.doJSON(ctx, "POST", "/api/agent/storage/ref", wire.StorageFileRefRequest{Path: canon}, &ref)
	return ref, err
}

// SetFileIndex replaces a file's manual search index if its content still
// matches ref.ContentID. A concurrent content change returns an error.
func (a *Agent) SetFileIndex(ctx context.Context, ref FileRef, text string) (FileRef, error) {
	if !a.runtimeAvailable() {
		return FileRef{}, a.runtimeUnavailable("SetFileIndex")
	}
	if ref.ID == "" || ref.ContentID == "" {
		return FileRef{}, errors.New("agentsdk: file ref id and content id are required")
	}
	var updated FileRef
	err := a.client.doJSON(ctx, "POST", "/api/agent/storage/index", wire.StorageSetIndexRequest{File: ref, Text: text}, &updated)
	return updated, err
}

// ListOpts controls ListDir.
type ListOpts struct {
	noUnkeyedLiterals

	// Recursive walks the entire subtree. Zero value (false) lists only
	// files directly under the path (one level only, like `ls`).
	Recursive bool
}

// ListDir enumerates files under `path`. Trusted: no caller access check. A
// non-empty path must belong to a registered directory. An empty path lists
// across the outermost registered directories without exposing undeclared
// storage prefixes. ErrNotFound identifies an absent requested directory,
// never a failure while traversing its descendants or aggregating roots.
func (a *Agent) ListDir(ctx context.Context, path string, opts ListOpts) ([]FileInfo, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("ListDir")
	}
	// path is a directory prefix; trailing slash is allowed for clarity.
	prefix := strings.TrimRight(path, "/")
	if prefix == "" {
		var files []FileInfo
		for _, d := range a.outermostDirectories() {
			listed, err := a.listDirRaw(ctx, d.Path, opts.Recursive)
			if err != nil {
				return nil, err
			}
			files = append(files, listed...)
		}
		return files, nil
	}
	var err error
	prefix, err = a.requireRegisteredStoragePath(prefix, true)
	if err != nil {
		return nil, err
	}
	files, err := a.listDirRaw(ctx, prefix, opts.Recursive)
	if _, absent := err.(*storagePathAbsentError); absent {
		return nil, ErrNotFound
	}
	return files, err
}

func (a *Agent) outermostDirectories() []*directory {
	var roots []*directory
	for _, candidate := range a.directories {
		outermost := true
		for _, other := range a.directories {
			if candidate != other && pathHasPrefix(candidate.Path, other.Path) {
				outermost = false
				break
			}
		}
		if outermost {
			roots = append(roots, candidate)
		}
	}
	return roots
}

// DeleteFile removes a file. Idempotent — missing files do not error.
// Trusted: no caller access check; registration is required.
func (a *Agent) DeleteFile(ctx context.Context, path string) error {
	if !a.runtimeAvailable() {
		return a.runtimeUnavailable("DeleteFile")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return err
	}
	return a.deleteFileRaw(ctx, canon)
}

// CopyFile server-side-copies a file from src to dst. The paths may live under
// different registered directories. Trusted: no caller access check.
func (a *Agent) CopyFile(ctx context.Context, src, dst string) error {
	if !a.runtimeAvailable() {
		return a.runtimeUnavailable("CopyFile")
	}
	dstCanon, err := a.requireRegisteredStoragePath(dst, false)
	if err != nil {
		return err
	}
	srcCanon, err := a.requireRegisteredStoragePath(src, false)
	if err != nil {
		return err
	}
	return a.copyFileRaw(ctx, srcCanon, dstCanon)
}

// ShareFileURL returns a presigned, unauthenticated, time-limited URL
// pointing at the given storage path. ttl <= 0 picks the server default
// (1h); the server caps anything over 24h. The URL is signed for the
// public S3 endpoint when configured, so it works from outside the docker
// network (browsers, LLM providers, external tools). Trusted: no caller access
// check; registration is required. The JS binding resolves LLM-supplied paths
// via ResolveFilePath.
//
// Use cases: embedding in markdown ([file](url)), sharing externally,
// cases where the agent's authenticated /__air/storage subdomain route
// isn't reachable for the recipient. The path must belong to a registered
// directory. For showing files in chat, prefer
// output({type:"file", source:path}).
func (a *Agent) ShareFileURL(ctx context.Context, path string, ttl time.Duration) (*ShareFileResponse, error) {
	if !a.runtimeAvailable() {
		return nil, a.runtimeUnavailable("ShareFileURL")
	}
	canon, err := a.requireRegisteredStoragePath(path, false)
	if err != nil {
		return nil, err
	}
	body := wire.ShareFileRequest{
		Path:           canon,
		ExpiresSeconds: int64(ttl.Seconds()),
	}
	var resp wire.ShareFileResponse
	if err := a.client.doJSON(ctx, "POST", "/api/agent/storage/share", body, &resp); err != nil {
		return nil, err
	}
	return &ShareFileResponse{URL: resp.URL, ExpiresAtMs: resp.ExpiresAtMs}, nil
}

// --- Internal helpers ---

func pathBase(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// publicURLForPath returns the URL at which `path` is fetchable on the
// agent's subdomain, e.g. "https://slug.example.com/__air/storage/reports/q1.csv".
// Whether the URL succeeds depends on the directory's Read cap and the
// caller's auth state — see serveStoragePath on the airlock side.
func (a *Agent) publicURLForPath(path string) string {
	return a.publicStorageBaseSnapshot() + "/" + escapeStoragePath(path)
}

// --- HTTP client (raw helpers — Trusted Go API wraps these) ---

// uploadReader hides seekability/GetBody from net/http: an upload is single-pass
// and must not be replayed after the server may have accepted bytes. Atomics
// permit inspection even when a transport returns before its body reader stops.
type uploadReader struct {
	ctx      context.Context
	r        io.Reader
	n        atomic.Int64
	terminal atomic.Pointer[error]
}

func (r *uploadReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		r.terminal.Store(&err)
		return 0, err
	}
	n, err := r.r.Read(p)
	r.n.Add(int64(n))
	if ctxErr := r.ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if err != nil {
		r.terminal.Store(&err)
	}
	return n, err
}

func (a *Agent) writeFileRaw(ctx context.Context, path string, data io.Reader, contentType, originalFilename string) (int64, error) {
	if data == nil {
		return 0, errors.New("agentsdk: fileWrite requires a reader")
	}
	body := &uploadReader{ctx: ctx, r: data}
	req, err := a.client.newRequest(ctx, "PUT", "/api/agent/storage/"+escapeStoragePath(path), body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	if originalFilename != "" {
		req.Header.Set("X-Filename", originalFilename)
	}
	// Redirects cannot establish that this endpoint committed the upload.
	// In particular, a 301/302 must not turn a PUT into a successful GET.
	client := *a.client.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("agentsdk: fileWrite %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if readErr != nil {
			return 0, fmt.Errorf("agentsdk: fileWrite %s: status %d: read response: %w", path, resp.StatusCode, readErr)
		}
		if err := storageDirectoryResponseError(b); err != nil {
			return 0, err
		}
		return 0, fmt.Errorf("agentsdk: fileWrite %s: status %d: %s", path, resp.StatusCode, string(b))
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	terminal := body.terminal.Load()
	if terminal == nil {
		return 0, fmt.Errorf("agentsdk: fileWrite %s: upload not fully consumed: %w", path, io.ErrUnexpectedEOF)
	}
	if *terminal != io.EOF {
		return 0, fmt.Errorf("agentsdk: fileWrite %s: read input: %w", path, *terminal)
	}
	return body.n.Load(), nil
}

func (a *Agent) openFileRaw(ctx context.Context, path string) (io.ReadCloser, error) {
	resp, err := a.client.do(ctx, "GET", "/api/agent/storage/"+escapeStoragePath(path), nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 404 {
		resp.Body.Close()
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err := storageDirectoryResponseError(b); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("agentsdk: openFile %s: status %d: %s", path, resp.StatusCode, string(b))
	}
	return resp.Body, nil
}

// openFileRangeRaw streams the inclusive byte range [start, end] via a ranged
// GET. A satisfiable range returns 206; the caller closes resp.Body.
func (a *Agent) openFileRangeRaw(ctx context.Context, path string, start, end int64) (io.ReadCloser, error) {
	resp, err := a.client.getRange(ctx, "/api/agent/storage/"+escapeStoragePath(path), start, end)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 404 {
		resp.Body.Close()
		return nil, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err := storageDirectoryResponseError(b); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("agentsdk: openFileRange %s: status %d: %s", path, resp.StatusCode, string(b))
	}
	return resp.Body, nil
}

func (a *Agent) deleteFileRaw(ctx context.Context, path string) error {
	resp, err := a.client.do(ctx, "DELETE", "/api/agent/storage/"+escapeStoragePath(path), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		if err := storageDirectoryResponseError(b); err != nil {
			return err
		}
		return fmt.Errorf("agentsdk: fileDelete %s: status %d: %s", path, resp.StatusCode, string(b))
	}
	return nil
}

func (a *Agent) statFileRaw(ctx context.Context, path string) (FileInfo, error) {
	body := struct {
		Path string `json:"path"`
	}{path}
	data, err := json.Marshal(body)
	if err != nil {
		return FileInfo{}, err
	}
	resp, err := a.client.do(ctx, "POST", "/api/agent/storage/info", bytes.NewReader(data))
	if err != nil {
		return FileInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return FileInfo{}, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		responseBody, _ := io.ReadAll(resp.Body)
		if err := storageDirectoryResponseError(responseBody); err != nil {
			return FileInfo{}, err
		}
		return FileInfo{}, fmt.Errorf("agentsdk: statFile %s: status %d: %s", path, resp.StatusCode, string(responseBody))
	}
	var info wire.FileInfo
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return FileInfo{}, fmt.Errorf("agentsdk: statFile %s: decode response: %w", path, err)
	}
	if info.Path == "" {
		info.Path = path
	}
	return fileInfoFromWire(info), nil
}

func (a *Agent) copyFileRaw(ctx context.Context, src, dst string) error {
	body := struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	}{src, dst}
	return a.client.doJSON(ctx, "POST", "/api/agent/storage/copy", body, nil)
}

func (a *Agent) listDirRaw(ctx context.Context, path string, recursive bool) ([]FileInfo, error) {
	q := url.Values{}
	q.Set("path", path)
	if recursive {
		q.Set("recursive", "true")
	}
	var files []wire.FileInfo
	if err := a.client.doJSON(ctx, "GET", "/api/agent/storage?"+q.Encode(), nil, &files); err != nil {
		return nil, err
	}
	out := make([]FileInfo, len(files))
	for i, info := range files {
		out[i] = fileInfoFromWire(info)
	}
	return out, nil
}

func escapeStoragePath(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

func storageDirectoryResponseError(body []byte) error {
	var response struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &response) == nil && strings.HasPrefix(response.Error, "storage path ") && strings.HasSuffix(response.Error, directoryNotRegisteredMessage) {
		return fmt.Errorf("%w: %s", ErrDirectoryNotRegistered, response.Error)
	}
	return nil
}
