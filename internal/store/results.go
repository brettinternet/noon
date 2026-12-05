package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	MaxResultBytes                = 16_384
	ResultSchemaVersion           = 1
	MaxResultSummaryBytes         = 1000
	MaxResultFindings             = 50
	MaxResultFindingTitleBytes    = 200
	MaxResultFindingDetailBytes   = 1000
	MaxResultFindingLocationBytes = 300
	MaxResultArtifacts            = 20
	MaxResultArtifactLabelBytes   = 200
	MaxResultArtifactPathBytes    = 500
	MaxResultArtifactURLBytes     = 500
)

// JobResult is a bounded, job-authored structured outcome stored beside a run log.
// It represents the job's own claims and never alters Noon's run status.
type JobResult struct {
	SchemaVersion int              `json:"schema_version"`
	Summary       string           `json:"summary"`
	Findings      []ResultFinding  `json:"findings,omitempty"`
	Artifacts     []ResultArtifact `json:"artifacts,omitempty"`
}

// ResultFinding is one bounded diagnostic item reported by a job.
type ResultFinding struct {
	Severity string `json:"severity,omitempty"`
	Title    string `json:"title"`
	Detail   string `json:"detail,omitempty"`
	Location string `json:"location,omitempty"`
}

// ResultArtifact is one unverified reference reported by a job.
// Noon never opens, reads, copies, or dereferences Path or URL.
type ResultArtifact struct {
	Label string `json:"label"`
	Path  string `json:"path,omitempty"`
	URL   string `json:"url,omitempty"`
}

// PrepareResultPath ensures the per-user results directory exists with 0700
// permissions and returns the per-run path for NOON_RESULT_FILE without
// creating the file.
func (s *Store) PrepareResultPath(runID int64) (string, error) {
	dir := filepath.Join(s.dir, "results")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create result directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("secure result directory: %w", err)
	}
	return filepath.Join(dir, fmt.Sprintf("%d.json", runID)), nil
}

// FinalizeResult validates the file written to NOON_RESULT_FILE after the job
// exits. Absent files return empty values. Untrusted invalid, oversized, or
// symlinked files are removed and reported with a sanitized error message.
func (s *Store) FinalizeResult(runID int64) (relativePath, status, errMsg string) {
	relative := filepath.ToSlash(filepath.Join("results", fmt.Sprintf("%d.json", runID)))
	path := filepath.Join(s.dir, filepath.FromSlash(relative))
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", ""
	}
	if err != nil {
		_ = os.Remove(path)
		return "", "invalid", "result file is not readable"
	}
	if info.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove(path)
		return "", "invalid", "result file must not be a symlink"
	}
	if !info.Mode().IsRegular() {
		if info.IsDir() {
			_ = os.RemoveAll(path)
		} else {
			_ = os.Remove(path)
		}
		return "", "invalid", "result file must be a regular file"
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", ""
	}
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
		_ = os.Remove(path)
		return "", "invalid", "result file must not be a symlink"
	}
	if err != nil {
		_ = os.Remove(path)
		return "", "invalid", "result file is not readable"
	}
	finfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "invalid", "result file is not readable"
	}
	if !finfo.Mode().IsRegular() {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "invalid", "result file must be a regular file"
	}
	if finfo.Size() > MaxResultBytes {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "oversized", fmt.Sprintf("result file exceeds %d bytes", MaxResultBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxResultBytes+1))
	if err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "invalid", "result file is not readable"
	}
	if len(data) > MaxResultBytes {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "oversized", fmt.Sprintf("result file exceeds %d bytes", MaxResultBytes)
	}
	if _, reason := ParseJobResult(data); reason != "" {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "invalid", reason
	}
	if err := file.Chmod(0o600); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", "invalid", "result file could not be secured"
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(path)
		return "", "invalid", "result file is not readable"
	}
	return relative, "ok", ""
}

// ParseJobResult strictly validates bounded JSON bytes and returns a sanitized
// error string that never quotes untrusted file contents.
func ParseJobResult(data []byte) (*JobResult, string) {
	if len(data) > MaxResultBytes {
		return nil, fmt.Sprintf("result file exceeds %d bytes", MaxResultBytes)
	}
	if !utf8.Valid(data) {
		return nil, "result file is not valid UTF-8"
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, "result file must be a JSON object"
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var result JobResult
	if err := dec.Decode(&result); err != nil {
		var syntaxErr *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &syntaxErr):
			return nil, "result file is not valid JSON"
		case errors.As(err, &typeErr):
			return nil, "result file has invalid field type"
		default:
			return nil, "result file contains unknown or invalid fields"
		}
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, "result file contains trailing data"
	}
	if result.SchemaVersion != ResultSchemaVersion {
		return nil, fmt.Sprintf("result schema_version must be %d", ResultSchemaVersion)
	}
	if strings.TrimSpace(result.Summary) == "" {
		return nil, "result summary is required"
	}
	if len(result.Summary) > MaxResultSummaryBytes {
		return nil, fmt.Sprintf("result summary exceeds %d bytes", MaxResultSummaryBytes)
	}
	if len(result.Findings) > MaxResultFindings {
		return nil, fmt.Sprintf("result findings exceed %d items", MaxResultFindings)
	}
	for _, finding := range result.Findings {
		switch finding.Severity {
		case "", "info", "warn", "error":
		default:
			return nil, "result finding severity must be info, warn, or error"
		}
		if strings.TrimSpace(finding.Title) == "" {
			return nil, "result finding title is required"
		}
		if len(finding.Title) > MaxResultFindingTitleBytes {
			return nil, fmt.Sprintf("result finding title exceeds %d bytes", MaxResultFindingTitleBytes)
		}
		if len(finding.Detail) > MaxResultFindingDetailBytes {
			return nil, fmt.Sprintf("result finding detail exceeds %d bytes", MaxResultFindingDetailBytes)
		}
		if len(finding.Location) > MaxResultFindingLocationBytes {
			return nil, fmt.Sprintf("result finding location exceeds %d bytes", MaxResultFindingLocationBytes)
		}
	}
	if len(result.Artifacts) > MaxResultArtifacts {
		return nil, fmt.Sprintf("result artifacts exceed %d items", MaxResultArtifacts)
	}
	for _, artifact := range result.Artifacts {
		if strings.TrimSpace(artifact.Label) == "" {
			return nil, "result artifact label is required"
		}
		if len(artifact.Label) > MaxResultArtifactLabelBytes {
			return nil, fmt.Sprintf("result artifact label exceeds %d bytes", MaxResultArtifactLabelBytes)
		}
		if len(artifact.Path) > MaxResultArtifactPathBytes {
			return nil, fmt.Sprintf("result artifact path exceeds %d bytes", MaxResultArtifactPathBytes)
		}
		if len(artifact.URL) > MaxResultArtifactURLBytes {
			return nil, fmt.Sprintf("result artifact url exceeds %d bytes", MaxResultArtifactURLBytes)
		}
	}
	return &result, ""
}

// ResultFilePath returns an absolute path only for a valid retained result path.
func (s *Store) ResultFilePath(run Run) (string, bool) {
	if !run.ResultPath.Valid || !validResultPath(run.ResultPath.String) {
		return "", false
	}
	return filepath.Join(s.dir, filepath.FromSlash(run.ResultPath.String)), true
}

// ReadRunResult reads and validates a retained result file without following symlinks.
func (s *Store) ReadRunResult(run Run) (*JobResult, string) {
	path, ok := s.ResultFilePath(run)
	if !ok {
		return nil, ""
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "result file is missing"
	}
	if errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.EMLINK) {
		return nil, "result file must not be a symlink"
	}
	if err != nil {
		return nil, "result file is not readable"
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, "result file must be a regular file"
	}
	if info.Size() > MaxResultBytes {
		return nil, fmt.Sprintf("result file exceeds %d bytes", MaxResultBytes)
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxResultBytes+1))
	if err != nil {
		return nil, "result file is not readable"
	}
	return ParseJobResult(data)
}

func removeResultFile(stateDir, relative string) error {
	if !validResultPath(relative) {
		return fmt.Errorf("unsafe result path %q", relative)
	}
	path := filepath.Join(stateDir, filepath.FromSlash(relative))
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove old run result: %w", err)
	}
	return nil
}

func validResultPath(relative string) bool {
	cleaned := filepath.Clean(filepath.FromSlash(relative))
	return !filepath.IsAbs(relative) &&
		cleaned == filepath.FromSlash(relative) &&
		strings.HasPrefix(cleaned, "results"+string(filepath.Separator)) &&
		!strings.HasPrefix(cleaned, ".."+string(filepath.Separator))
}
