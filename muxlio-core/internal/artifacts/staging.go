package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ScopedTransferTTL bounds presigned direct URLs and assignment upload grants
// so residual access after revocation or lease loss stays narrowly bounded.
const ScopedTransferTTL = 5 * time.Minute

// ScopedPlanOptions configures assignment-scoped transfer planning.
type ScopedPlanOptions struct {
	StageID     string
	UploadGrant string
	TTL         time.Duration
}

// StagingDriver isolates uncommitted uploads from canonical CAS until fenced
// finalization verifies ownership, digest, and exact declared size.
type StagingDriver interface {
	Driver
	PutStagedStream(ctx context.Context, stageID string, src io.Reader, mime, expectedDigest string, expectedSize int64) (Ref, error)
	PromoteStaged(ctx context.Context, stageID, expectedDigest, mime string, expectedSize int64) (Ref, error)
	DeleteStaged(ctx context.Context, stageID string) error
}

func validateStageID(stageID string) error {
	if stageID == "" || len(stageID) > 128 || stageID == "." || stageID == ".." {
		return fmt.Errorf("muxlio: invalid artifact staging id")
	}
	for _, c := range stageID {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return fmt.Errorf("muxlio: invalid artifact staging id")
		}
	}
	return nil
}

func (s *Local) stagingPath(stageID string) (string, error) {
	if err := validateStageID(stageID); err != nil {
		return "", err
	}
	return filepath.Join(s.root, ".staging", stageID), nil
}

// PutStagedStream stores bytes under .staging/<stageID> after verifying digest and size.
// Staged objects are invisible to GetStream and Has until PromoteStaged succeeds.
func (s *Local) PutStagedStream(ctx context.Context, stageID string, src io.Reader, mime, expectedDigest string, expectedSize int64) (Ref, error) {
	if _, err := s.path(expectedDigest); err != nil {
		return Ref{}, err
	}
	stagePath, err := s.stagingPath(stageID)
	if err != nil {
		return Ref{}, err
	}
	if expectedSize < 0 || expectedSize > MaxTransferBytes {
		return Ref{}, fmt.Errorf("muxlio: artifact size exceeds transfer limit")
	}
	if err := ctx.Err(); err != nil {
		return Ref{}, err
	}
	stageDir := filepath.Dir(stagePath)
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return Ref{}, fmt.Errorf("muxlio: create artifact staging dir: %w", err)
	}
	tmp, err := os.CreateTemp(stageDir, ".upload-*")
	if err != nil {
		return Ref{}, fmt.Errorf("muxlio: create artifact staging file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	h := sha256.New()
	limit := expectedSize + 1
	if expectedSize == 0 {
		limit = MaxTransferBytes + 1
	}
	n, err := io.Copy(tmp, io.TeeReader(io.LimitReader(&contextReader{ctx: ctx, r: src}, limit), h))
	if err != nil {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: read staged artifact upload: %w", err)
	}
	if n > MaxTransferBytes || (expectedSize >= 0 && n != expectedSize) {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: staged artifact size %d does not match declared %d: %w", n, expectedSize, ErrIntegrity)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: sync staged artifact upload: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return Ref{}, fmt.Errorf("muxlio: close staged artifact upload: %w", err)
	}
	got := "sha256:" + hex.EncodeToString(h.Sum(nil))
	if got != expectedDigest {
		return Ref{}, fmt.Errorf("muxlio: uploaded digest %q does not match expected %q: %w", got, expectedDigest, ErrIntegrity)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Rename(tmpName, stagePath); err != nil {
		return Ref{}, fmt.Errorf("muxlio: persist staged artifact: %w", err)
	}
	return Ref{Digest: expectedDigest, Mime: mime, Size: n}, nil
}

// PromoteStaged verifies staged bytes and atomically publishes them into canonical CAS.
func (s *Local) PromoteStaged(ctx context.Context, stageID, expectedDigest, mime string, expectedSize int64) (Ref, error) {
	destPath, err := s.path(expectedDigest)
	if err != nil {
		return Ref{}, err
	}
	stagePath, err := s.stagingPath(stageID)
	if err != nil {
		return Ref{}, err
	}
	if err := ctx.Err(); err != nil {
		return Ref{}, err
	}
	f, err := os.Open(stagePath)
	if err != nil {
		if os.IsNotExist(err) {
			return Ref{}, fmt.Errorf("muxlio: staged artifact %q: %w", stageID, ErrNotFound)
		}
		return Ref{}, fmt.Errorf("muxlio: open staged artifact: %w", err)
	}
	h := sha256.New()
	n, readErr := io.Copy(h, io.LimitReader(&contextReader{ctx: ctx, r: f}, MaxTransferBytes+1))
	_ = f.Close()
	if readErr != nil {
		return Ref{}, fmt.Errorf("muxlio: verify staged artifact: %w", readErr)
	}
	if n > MaxTransferBytes || (expectedSize >= 0 && n != expectedSize) {
		_ = os.Remove(stagePath)
		return Ref{}, fmt.Errorf("muxlio: staged artifact size %d does not match declared %d: %w", n, expectedSize, ErrIntegrity)
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != expectedDigest {
		_ = os.Remove(stagePath)
		return Ref{}, fmt.Errorf("muxlio: staged artifact digest mismatch: %w", ErrIntegrity)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return Ref{}, fmt.Errorf("muxlio: create artifact directory: %w", err)
	}
	if _, err := os.Stat(destPath); err == nil {
		existing, err := os.Open(destPath)
		if err != nil {
			return Ref{}, fmt.Errorf("muxlio: open existing artifact: %w", err)
		}
		eh := sha256.New()
		en, copyErr := io.Copy(eh, existing)
		closeErr := existing.Close()
		if copyErr != nil || closeErr != nil || en != n || "sha256:"+hex.EncodeToString(eh.Sum(nil)) != expectedDigest {
			return Ref{}, fmt.Errorf("muxlio: existing artifact %q: %w", expectedDigest, ErrIntegrity)
		}
		if err := s.clearExpired(expectedDigest); err != nil {
			return Ref{}, err
		}
		return Ref{Digest: expectedDigest, Mime: mime, Size: n}, nil
	} else if !os.IsNotExist(err) {
		return Ref{}, fmt.Errorf("muxlio: inspect artifact: %w", err)
	}
	if err := os.Link(stagePath, destPath); err != nil {
		return Ref{}, fmt.Errorf("muxlio: publish staged artifact: %w", err)
	}
	if err := s.clearExpired(expectedDigest); err != nil {
		return Ref{}, err
	}
	return Ref{Digest: expectedDigest, Mime: mime, Size: n}, nil
}

// DeleteStaged removes an uncommitted staged upload if present.
func (s *Local) DeleteStaged(_ context.Context, stageID string) error {
	stagePath, err := s.stagingPath(stageID)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(stagePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// CleanExpiredStaging deletes uncommitted local staging files older than before.
func (s *Local) CleanExpiredStaging(before time.Time) (int, error) {
	dir := filepath.Join(s.root, ".staging")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return 0, nil
	}
	removed := 0
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.ModTime().Before(before) {
			if rmErr := os.Remove(p); rmErr == nil {
				removed++
			}
		}
		return nil
	})
	return removed, err
}

func (s *S3) stagingURL(stageID string) (*url.URL, error) {
	if err := validateStageID(stageID); err != nil {
		return nil, err
	}
	base, _ := url.Parse(s.config.Endpoint)
	base.Path = "/" + strings.TrimPrefix(path.Join(base.Path, s.config.Bucket, ".staging", stageID), "/")
	return base, nil
}

func (s *S3) stagingRequest(ctx context.Context, method, stageID string, body io.Reader, payloadHash string, contentLength int64) (*http.Response, error) {
	u, err := s.stagingURL(stageID)
	if err != nil {
		return nil, err
	}
	return s.signedURLRequest(ctx, method, u, body, payloadHash, contentLength)
}

// PresignedStagingPutURL signs a bounded-TTL SigV4 PUT URL to .staging/<stageID>
// with the exact SHA-256 payload hash locked in X-Amz-Content-Sha256.
// Even if used during its residual TTL window after revocation, bytes land only
// in isolated staging and never become visible in canonical CAS without Finalize.
func (s *S3) PresignedStagingPutURL(ctx context.Context, stageID, expectedDigest string, expires time.Duration) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if _, err := s.objectURL(expectedDigest); err != nil {
		return "", err
	}
	u, err := s.stagingURL(stageID)
	if err != nil {
		return "", err
	}
	if expires <= 0 || expires > ScopedTransferTTL {
		expires = ScopedTransferTTL
	}
	return s.presignURL(u, http.MethodPut, expectedDigest[7:], expires), nil
}

// PutStagedStream uploads verified bytes into .staging/<stageID> on S3.
func (s *S3) PutStagedStream(ctx context.Context, stageID string, src io.Reader, mime, expectedDigest string, expectedSize int64) (Ref, error) {
	if _, err := s.objectURL(expectedDigest); err != nil {
		return Ref{}, err
	}
	if err := validateStageID(stageID); err != nil {
		return Ref{}, err
	}
	if expectedSize < 0 || expectedSize > MaxTransferBytes {
		return Ref{}, fmt.Errorf("muxlio: artifact size exceeds transfer limit")
	}
	tmp, err := os.CreateTemp("", "muxlio-s3-stage-*")
	if err != nil {
		return Ref{}, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(&contextReader{ctx: ctx, r: src}, MaxTransferBytes+1))
	if err != nil {
		_ = tmp.Close()
		return Ref{}, err
	}
	if n > MaxTransferBytes || (expectedSize >= 0 && n != expectedSize) {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: %w", ErrIntegrity)
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != expectedDigest {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: %w", ErrIntegrity)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return Ref{}, err
	}
	body := io.ReadCloser(io.NopCloser(tmp))
	if n == 0 {
		body = http.NoBody
	}
	resp, err := s.stagingRequest(ctx, http.MethodPut, stageID, body, expectedDigest[7:], n)
	closeErr := tmp.Close()
	if err != nil {
		return Ref{}, fmt.Errorf("muxlio: S3 staged upload failed")
	}
	if closeErr != nil {
		resp.Body.Close()
		return Ref{}, closeErr
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Ref{}, fmt.Errorf("muxlio: S3 staged upload returned HTTP %d", resp.StatusCode)
	}
	return Ref{Digest: expectedDigest, Mime: mime, Size: n}, nil
}

// PromoteStaged fetches .staging/<stageID> from S3, verifies exact digest and size,
// publishes canonical <bucket>/<digest[7:]>, and removes the staging object.
func (s *S3) PromoteStaged(ctx context.Context, stageID, expectedDigest, mime string, expectedSize int64) (Ref, error) {
	if _, err := s.objectURL(expectedDigest); err != nil {
		return Ref{}, err
	}
	resp, err := s.stagingRequest(ctx, http.MethodGet, stageID, nil, hex.EncodeToString(sha256.New().Sum(nil)), 0)
	if err != nil {
		return Ref{}, fmt.Errorf("muxlio: S3 staged download failed")
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return Ref{}, fmt.Errorf("muxlio: staged artifact %q: %w", stageID, ErrNotFound)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return Ref{}, fmt.Errorf("muxlio: S3 staged download returned HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp("", "muxlio-s3-promote-*")
	if err != nil {
		resp.Body.Close()
		return Ref{}, err
	}
	name := tmp.Name()
	defer os.Remove(name)
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(&contextReader{ctx: ctx, r: resp.Body}, MaxTransferBytes+1))
	_ = resp.Body.Close()
	if copyErr != nil {
		_ = tmp.Close()
		return Ref{}, copyErr
	}
	if n > MaxTransferBytes || (expectedSize >= 0 && n != expectedSize) {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: staged artifact size mismatch: %w", ErrIntegrity)
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != expectedDigest {
		_ = tmp.Close()
		return Ref{}, fmt.Errorf("muxlio: staged artifact digest mismatch: %w", ErrIntegrity)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		_ = tmp.Close()
		return Ref{}, err
	}
	body := io.ReadCloser(io.NopCloser(tmp))
	if n == 0 {
		body = http.NoBody
	}
	putResp, putErr := s.request(ctx, http.MethodPut, expectedDigest, body, expectedDigest[7:], n)
	closeErr := tmp.Close()
	if putErr != nil {
		return Ref{}, fmt.Errorf("muxlio: S3 promote failed")
	}
	if closeErr != nil {
		putResp.Body.Close()
		return Ref{}, closeErr
	}
	putStatus := putResp.StatusCode
	putResp.Body.Close()
	if putStatus < 200 || putStatus >= 300 {
		return Ref{}, fmt.Errorf("muxlio: S3 promote returned HTTP %d", putStatus)
	}
	return Ref{Digest: expectedDigest, Mime: mime, Size: n}, nil
}

// DeleteStaged deletes an uncommitted .staging/<stageID> object from S3.
func (s *S3) DeleteStaged(ctx context.Context, stageID string) error {
	resp, err := s.stagingRequest(ctx, http.MethodDelete, stageID, nil, hex.EncodeToString(sha256.New().Sum(nil)), 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("muxlio: S3 delete staged returned HTTP %d", resp.StatusCode)
}

func (t Tiered) PutStagedStream(ctx context.Context, stageID string, src io.Reader, mime, expectedDigest string, expectedSize int64) (Ref, error) {
	if expectedSize >= t.Threshold {
		if s3Stage, ok := t.S3.(StagingDriver); ok {
			tmp, err := os.CreateTemp("", "muxlio-tier-stage-*")
			if err != nil {
				return Ref{}, err
			}
			defer os.Remove(tmp.Name())
			defer tmp.Close()
			if _, err := io.Copy(tmp, &contextReader{ctx: ctx, r: src}); err != nil {
				return Ref{}, err
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				return Ref{}, err
			}
			if ref, err := s3Stage.PutStagedStream(ctx, stageID, tmp, mime, expectedDigest, expectedSize); err == nil {
				return ref, nil
			}
			if _, err := tmp.Seek(0, io.SeekStart); err != nil {
				return Ref{}, err
			}
			if localStage, ok := t.Local.(StagingDriver); ok {
				return localStage.PutStagedStream(ctx, stageID, tmp, mime, expectedDigest, expectedSize)
			}
		}
	}
	if localStage, ok := t.Local.(StagingDriver); ok {
		return localStage.PutStagedStream(ctx, stageID, src, mime, expectedDigest, expectedSize)
	}
	return Ref{}, fmt.Errorf("muxlio: staging unsupported by local artifact driver")
}

func (t Tiered) PromoteStaged(ctx context.Context, stageID, expectedDigest, mime string, expectedSize int64) (Ref, error) {
	if localStage, ok := t.Local.(StagingDriver); ok {
		if ref, err := localStage.PromoteStaged(ctx, stageID, expectedDigest, mime, expectedSize); err == nil {
			return ref, nil
		}
	}
	if s3Stage, ok := t.S3.(StagingDriver); ok {
		return s3Stage.PromoteStaged(ctx, stageID, expectedDigest, mime, expectedSize)
	}
	return Ref{}, fmt.Errorf("muxlio: staged artifact %q: %w", stageID, ErrNotFound)
}

func (t Tiered) DeleteStaged(ctx context.Context, stageID string) error {
	var firstErr error
	if localStage, ok := t.Local.(StagingDriver); ok {
		if err := localStage.DeleteStaged(ctx, stageID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s3Stage, ok := t.S3.(StagingDriver); ok {
		if err := s3Stage.DeleteStaged(ctx, stageID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (f Fallback) PutStagedStream(ctx context.Context, stageID string, src io.Reader, mime, expectedDigest string, expectedSize int64) (Ref, error) {
	tmp, err := os.CreateTemp("", "muxlio-fallback-stage-*")
	if err != nil {
		return Ref{}, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if _, err := io.Copy(tmp, &contextReader{ctx: ctx, r: src}); err != nil {
		return Ref{}, err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return Ref{}, err
	}
	if pStage, ok := f.Primary.(StagingDriver); ok {
		if ref, err := pStage.PutStagedStream(ctx, stageID, tmp, mime, expectedDigest, expectedSize); err == nil {
			return ref, nil
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			return Ref{}, err
		}
	}
	if lStage, ok := f.Local.(StagingDriver); ok {
		return lStage.PutStagedStream(ctx, stageID, tmp, mime, expectedDigest, expectedSize)
	}
	return Ref{}, fmt.Errorf("muxlio: staging unsupported by fallback driver")
}

func (f Fallback) PromoteStaged(ctx context.Context, stageID, expectedDigest, mime string, expectedSize int64) (Ref, error) {
	if pStage, ok := f.Primary.(StagingDriver); ok {
		if ref, err := pStage.PromoteStaged(ctx, stageID, expectedDigest, mime, expectedSize); err == nil {
			return ref, nil
		}
	}
	if lStage, ok := f.Local.(StagingDriver); ok {
		return lStage.PromoteStaged(ctx, stageID, expectedDigest, mime, expectedSize)
	}
	return Ref{}, fmt.Errorf("muxlio: staged artifact %q: %w", stageID, ErrNotFound)
}

func (f Fallback) DeleteStaged(ctx context.Context, stageID string) error {
	var firstErr error
	if pStage, ok := f.Primary.(StagingDriver); ok {
		if err := pStage.DeleteStaged(ctx, stageID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if lStage, ok := f.Local.(StagingDriver); ok {
		if err := lStage.DeleteStaged(ctx, stageID); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// In-memory Store driver + StagingDriver adapters so tests using artifacts.New()
// have identical staging isolation semantics.
var memStagedMu sync.Mutex
var memStaged = map[*Store]map[string]*Blob{}

func (s *Store) PutStream(ctx context.Context, src io.Reader, mime, expectedDigest string) (Ref, error) {
	if expectedDigest != "" {
		if _, err := parseDigest(expectedDigest); err != nil {
			return Ref{}, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(&contextReader{ctx: ctx, r: src}, MaxTransferBytes+1))
	if err != nil {
		return Ref{}, err
	}
	if int64(len(data)) > MaxTransferBytes {
		return Ref{}, fmt.Errorf("muxlio: artifact size exceeds transfer limit")
	}
	sum := sha256.Sum256(data)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if expectedDigest != "" && got != expectedDigest {
		return Ref{}, fmt.Errorf("muxlio: uploaded digest %q does not match expected %q: %w", got, expectedDigest, ErrIntegrity)
	}
	b, err := s.Put(data, mime)
	if err != nil {
		return Ref{}, err
	}
	return Ref{Digest: b.Digest, Mime: b.Mime, Size: b.Size}, nil
}

func (s *Store) GetStream(_ context.Context, digest string) (io.ReadCloser, Ref, error) {
	if _, err := parseDigest(digest); err != nil {
		return nil, Ref{}, err
	}
	b, err := s.Get(digest)
	if err != nil {
		return nil, Ref{}, fmt.Errorf("muxlio: artifact %q: %w", digest, ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(b.Data)), Ref{Digest: b.Digest, Mime: b.Mime, Size: b.Size}, nil
}

func (s *Store) PutStagedStream(ctx context.Context, stageID string, src io.Reader, mime, expectedDigest string, expectedSize int64) (Ref, error) {
	if _, err := parseDigest(expectedDigest); err != nil {
		return Ref{}, err
	}
	if err := validateStageID(stageID); err != nil {
		return Ref{}, err
	}
	data, err := io.ReadAll(io.LimitReader(&contextReader{ctx: ctx, r: src}, MaxTransferBytes+1))
	if err != nil {
		return Ref{}, err
	}
	if int64(len(data)) > MaxTransferBytes || (expectedSize >= 0 && int64(len(data)) != expectedSize) {
		return Ref{}, fmt.Errorf("muxlio: %w", ErrIntegrity)
	}
	sum := sha256.Sum256(data)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if got != expectedDigest {
		return Ref{}, fmt.Errorf("muxlio: %w", ErrIntegrity)
	}
	memStagedMu.Lock()
	defer memStagedMu.Unlock()
	if memStaged[s] == nil {
		memStaged[s] = make(map[string]*Blob)
	}
	memStaged[s][stageID] = &Blob{Digest: got, Data: append([]byte(nil), data...), Mime: mime, Size: int64(len(data))}
	return Ref{Digest: got, Mime: mime, Size: int64(len(data))}, nil
}

func (s *Store) PromoteStaged(_ context.Context, stageID, expectedDigest, mime string, expectedSize int64) (Ref, error) {
	if _, err := parseDigest(expectedDigest); err != nil {
		return Ref{}, err
	}
	memStagedMu.Lock()
	var staged *Blob
	if m := memStaged[s]; m != nil {
		staged = m[stageID]
	}
	memStagedMu.Unlock()
	if staged == nil {
		return Ref{}, fmt.Errorf("muxlio: staged artifact %q: %w", stageID, ErrNotFound)
	}
	if staged.Digest != expectedDigest || (expectedSize >= 0 && staged.Size != expectedSize) {
		return Ref{}, fmt.Errorf("muxlio: %w", ErrIntegrity)
	}
	outMime := mime
	if outMime == "" {
		outMime = staged.Mime
	}
	b, err := s.Put(staged.Data, outMime)
	if err != nil {
		return Ref{}, err
	}
	return Ref{Digest: b.Digest, Mime: outMime, Size: b.Size}, nil
}

func (s *Store) DeleteStaged(_ context.Context, stageID string) error {
	memStagedMu.Lock()
	defer memStagedMu.Unlock()
	if m := memStaged[s]; m != nil {
		delete(m, stageID)
	}
	return nil
}

// CleanStaging removes expired staging files on any wrapped Local tier and deletes
// explicit aborted stage IDs across Local and S3 drivers.
func CleanStaging(ctx context.Context, driver Driver, stageIDs []string, before time.Time) error {
	var firstErr error
	if sd, ok := driver.(StagingDriver); ok {
		for _, id := range stageIDs {
			if id == "" {
				continue
			}
			if err := sd.DeleteStaged(ctx, id); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if local, ok := LocalTier(driver); ok && !before.IsZero() {
		if _, err := local.CleanExpiredStaging(before); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
