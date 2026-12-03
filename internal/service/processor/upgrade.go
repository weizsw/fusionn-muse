package processor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.uber.org/zap"

	"github.com/fusionn-muse/internal/config"
	"github.com/fusionn-muse/internal/fileops"
	"github.com/fusionn-muse/internal/mediaintake"
	"github.com/fusionn-muse/internal/queue"
	"github.com/fusionn-muse/pkg/logger"
)

// reuseFullProcessing records that an Upgrade had nothing earlier to reuse and
// was processed from the beginning. It is stored on the Job so a later Attempt
// never mistakes the Upgrade's own new Transcription for an earlier version's.
const reuseFullProcessing = "full_processing"

// recordUpgradeReuse chooses what an Upgrade takes over and stores both the kind
// and the adopted path before any later stage runs. Recording the path matters as
// much as the kind: a later Attempt must use the file that was actually adopted,
// not the one current settings would name.
func (s *Service) recordUpgradeReuse(ctx context.Context, job *queue.Job, cfg config.Config) error {
	claimed, err := job.ClaimedPaths(ctx)
	if err != nil {
		return fmt.Errorf("read claimed outputs: %w", err)
	}
	if path := s.earlierTranslatedSubtitle(job, cfg, claimed); path != "" {
		job.TranslatedPath = path
		return job.RecordReuse(ctx, queue.ReuseTranslatedSubtitle)
	}
	if path := s.upgradeTranscriptionPath(job); regularFileExists(path) {
		job.SubtitlePath = path
		return job.RecordReuse(ctx, queue.ReuseTranscription)
	}
	return job.RecordReuse(ctx, reuseFullProcessing)
}

// earlierTranslatedSubtitle is the earlier version's published subtitle this Job
// may reuse, or "" when there is none. The candidate set is exactly the paths the
// Job owns after the takeover — inherited claims and adopted unowned files — so a
// subtitle belonging to another output name or another Job can never be selected.
// The current language suffix wins; among several claimed tracks the first in
// sorted order wins, so the choice is deterministic and the exact path is what gets
// recorded. A light delivery publishes a sidecar with its original extension, so
// every supported subtitle format counts, not only .srt.
func (s *Service) earlierTranslatedSubtitle(job *queue.Job, cfg config.Config, claimed []string) string {
	var available []string
	for _, path := range claimed {
		if filepath.Dir(filepath.Clean(path)) != filepath.Clean(s.folders.Subtitles) {
			continue
		}
		if !isSubtitlePath(path) || !regularFileExists(path) {
			continue
		}
		available = append(available, path)
	}
	if len(available) == 0 {
		return ""
	}
	preferred := s.upgradeTranslatedPath(job, cfg)
	for _, path := range available {
		if filepath.Clean(path) == filepath.Clean(preferred) {
			return path
		}
	}
	return available[0]
}

// isSubtitlePath reports whether path has a supported subtitle extension. It
// mirrors mediaintake's sidecar detection, which is not exported.
func isSubtitlePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".srt", ".ass", ".ssa", ".vtt":
		return true
	default:
		return false
	}
}

// upgradeTranslatedPath is the canonical published subtitle of the earlier
// version: the path this Job publishes to when it translates itself.
func (s *Service) upgradeTranslatedPath(job *queue.Job, cfg config.Config) string {
	outputName := mediaintake.CleanVideoFilename(job.FileName)
	return filepath.Join(s.folders.Subtitles, subtitleOutputName(outputName, ".srt", cfg.Subtitle.LanguageSuffix))
}

// upgradeTranscriptionPath is the canonical Transcription of the earlier version.
func (s *Service) upgradeTranscriptionPath(job *queue.Job) string {
	return filepath.Join(s.folders.Transcriptions, subtitleOutputName(mediaintake.CleanVideoFilename(job.FileName), ".srt", ""))
}

// earlierMediaPaths lists every canonical media location of the output name. An
// Upgrade may find the earlier version's media at any of them.
func (s *Service) earlierMediaPaths(job *queue.Job) []string {
	names := []string{job.FileName}
	if cleaned := mediaintake.CleanVideoFilename(job.FileName); cleaned != job.FileName {
		names = append(names, cleaned)
	}
	folders := []string{s.folders.Staging, s.folders.Process, s.folders.Failed, s.folders.Scraping}
	paths := make([]string, 0, len(names)*len(folders))
	for _, folder := range folders {
		for _, name := range names {
			paths = append(paths, filepath.Join(folder, name))
		}
	}
	return paths
}

// removeEarlierMedia deletes the earlier version's media at its canonical
// locations, but only when its content is one of the earlier Jobs' signatures.
// A file that matches nothing is never deleted: the Job reports an artifact
// conflict instead, because that file either belongs to somebody else or was
// never recorded as an earlier result.
//
// keep holds the paths that carry the Upgrade's own media; they are moved, not
// deleted. It runs before delivery moves the new video, so the earlier media and
// the new one never swap silently.
func (s *Service) removeEarlierMedia(ctx context.Context, job *queue.Job, keep ...string) error {
	if !job.IsUpgrade {
		return nil
	}
	kept := make(map[string]bool, len(keep))
	for _, path := range keep {
		if path != "" {
			kept[filepath.Clean(path)] = true
		}
	}
	for _, path := range s.earlierMediaPaths(job) {
		cleaned := filepath.Clean(path)
		if kept[cleaned] {
			continue
		}
		if err := s.removeEarlierMediaAt(ctx, job, cleaned); err != nil {
			return err
		}
	}
	return s.removeHeldEarlierMedia(job)
}

// removeHeldEarlierMedia deletes the earlier copies a previous Attempt displaced,
// so a completed Upgrade leaves none of the earlier version behind. It walks this
// Job's holding folder and every superseded Job's, because an intermediate
// Upgrade may have displaced a copy and then failed before delivering, and the
// later takeover inherits those copies. Each file is still checked against the
// recorded signature: the holding folder is inside the Job's own directory, but
// the signature is what makes deletion safe.
func (s *Service) removeHeldEarlierMedia(job *queue.Job) error {
	owners := append([]string{job.ID}, job.UpgradedFrom...)
	for _, owner := range owners {
		if err := s.removeHeldEarlierMediaOf(job, owner); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) removeHeldEarlierMediaOf(job *queue.Job, owner string) error {
	root := filepath.Join(s.folders.Failed, ".upgrade-earlier", owner)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %s: %w", queue.ErrArtifactUnavailable, root, err)
	}
	for _, entry := range entries {
		path := filepath.Join(root, entry.Name())
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("%w: %s: %w", queue.ErrArtifactUnavailable, path, err)
		}
		if !info.Mode().IsRegular() || !matchesEarlierSignature(job, queue.FileSignature(path)) {
			return fmt.Errorf("%w: held earlier media at %s does not match any superseded Job", queue.ErrArtifactConflict, path)
		}
		if err := fileops.Remove(path); err != nil {
			return fmt.Errorf("remove held earlier media: %w", err)
		}
	}
	if err := fileops.Remove(root); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove earlier media holding folder: %w", err)
	}
	return nil
}

// setAsideEarlierMedia frees a canonical path the new media must occupy when an
// earlier version's leftover still sits there. The earlier file is moved into the
// Upgrade's own holding directory and is never deleted here: earlier media must
// not leave the filesystem before delivery, and two different earlier versions
// must both survive. Delivery removes them after the signature check. Anything
// that is not an earlier version is left for the normal rules, which fail the Job.
func (s *Service) setAsideEarlierMedia(ctx context.Context, job *queue.Job, path string) error {
	if !job.IsUpgrade {
		return nil
	}
	path = filepath.Clean(path)
	signature := queue.FileSignature(path)
	if !s.isEarlierMedia(job, path) {
		return nil
	}
	holding, err := s.earlierMediaHoldingPath(job, path, signature)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(holding), 0755); err != nil {
		return fmt.Errorf("prepare earlier media holding folder: %w", err)
	}
	if regularFileExists(holding) {
		// A crash between creating the held copy and removing the source leaves the
		// same content in both places, and it would wedge every Resume. The canonical
		// copy may be unlinked only when its signature is EXACTLY the held one; a
		// mismatching slot is a conflict, never a reason to delete.
		if queue.FileSignature(holding) != signature {
			return fmt.Errorf("%w: earlier media at %s cannot move aside, %s holds different content", queue.ErrArtifactConflict, path, holding)
		}
		if err := fileops.Remove(path); err != nil {
			return fmt.Errorf("remove duplicated earlier media: %w", err)
		}
		logger.Component("pipeline").Info(ctx, "earlier_media_duplicate_removed", "Earlier version media already held aside",
			zap.String("path", path), zap.String("holding", holding))
		return nil
	}
	if err := fileops.MoveNoReplace(ctx, path, holding); err != nil {
		return fmt.Errorf("move earlier media aside: %w", err)
	}
	logger.Component("pipeline").Info(ctx, "earlier_media_set_aside", "Earlier version media moved aside",
		zap.String("from", path), zap.String("to", holding))
	return nil
}

// earlierMediaHoldingPath names where one displaced earlier file waits until
// delivery. It is derived from the Job ID, the source folder and the file's own
// signature, so it is stable across Attempts, never collides with another canonical
// location, and never merges two different earlier versions into one name.
func (s *Service) earlierMediaHoldingPath(job *queue.Job, sourcePath, signature string) (string, error) {
	name := filepath.Clean(sourcePath)
	qualified := ""
	for _, folder := range []struct{ prefix, path string }{
		{"process", s.folders.Process},
		{"staging", s.folders.Staging},
		{"failed", s.folders.Failed},
		{"scraping", s.folders.Scraping},
	} {
		if folder.path == "" {
			continue
		}
		rel, err := filepath.Rel(filepath.Clean(folder.path), name)
		if err == nil && !escapes(rel) {
			qualified = folder.prefix + "-" + rel
			break
		}
	}
	if qualified == "" {
		return "", fmt.Errorf("%w: earlier media at %s is outside every known folder", queue.ErrArtifactConflict, sourcePath)
	}
	digest := strings.TrimPrefix(signature, "sha256-sample:")
	if digest == "" {
		return "", fmt.Errorf("%w: earlier media at %s has no readable content", queue.ErrArtifactConflict, sourcePath)
	}
	if len(digest) > 16 {
		digest = digest[:16]
	}
	return filepath.Join(s.folders.Failed, ".upgrade-earlier", job.ID, digest+"-"+filepath.Base(qualified)), nil
}

func escapes(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel)
}

// isEarlierMedia reports whether path holds an earlier version's media, by the
// content signature recorded at takeover. A symlink or a non-regular file is
// never an artifact, so it is never treated as signed media.
func (s *Service) isEarlierMedia(job *queue.Job, path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return false
	}
	return matchesEarlierSignature(job, queue.FileSignature(path))
}

// earlierPath reports whether path holds, or links to, an earlier version this Job
// took over. It does not decide whether that file may be deleted: delivery does
// that with a regular-file and signature check.
func earlierPath(job *queue.Job, path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	if !info.Mode().IsRegular() {
		return true
	}
	return matchesEarlierSignature(job, queue.FileSignature(path))
}

// matchesEarlierSignature reports whether signature belongs to an earlier version
// this Job took over.
func matchesEarlierSignature(job *queue.Job, signature string) bool {
	if signature == "" {
		return false
	}
	for _, known := range job.EarlierSignatures {
		if known != "" && known == signature {
			return true
		}
	}
	return false
}

// removeEarlierMediaAt removes one path when its content is an earlier version's.
func (s *Service) removeEarlierMediaAt(ctx context.Context, job *queue.Job, path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("%w: %s: %w", queue.ErrArtifactUnavailable, path, err)
	}
	if !info.Mode().IsRegular() {
		// A symlink or a directory is never a signed earlier result, and it is
		// never deleted: it conflicts.
		return fmt.Errorf("%w: earlier media at %s is not a regular file", queue.ErrArtifactConflict, path)
	}
	if !matchesEarlierSignature(job, queue.FileSignature(path)) {
		if job.ContentSignature != "" && queue.FileSignature(path) == job.ContentSignature {
			// This Job's own media already reached the path, so a retried delivery
			// must leave it alone.
			return nil
		}
		return fmt.Errorf("%w: earlier media at %s does not match any superseded Job", queue.ErrArtifactConflict, path)
	}
	if err := fileops.Remove(path); err != nil {
		return fmt.Errorf("remove earlier media: %w", err)
	}
	logger.Component("pipeline").Info(ctx, "earlier_media_removed", "Earlier version media removed",
		zap.String("path", path))
	return nil
}

// adoptEarlierTranscription records the earlier version's Transcription as this
// Job's own completed Transcription stage. It runs in the Transcription lane and
// performs no ASR work: the point is the durable checkpoint, so a later Resume
// starts at Translation.
func (s *Service) adoptEarlierTranscription(ctx context.Context, job *queue.Job, singleStage bool) error {
	if err := job.BeginStage(ctx, queue.StageTranscribing); err != nil {
		return err
	}
	if err := validateArtifact(job.SubtitlePath); err != nil {
		return err
	}
	logger.Component("pipeline").Info(ctx, "earlier_transcription_adopted", "Earlier version Transcription adopted",
		zap.String("stage", string(queue.StageTranscribing)), zap.String("path", job.SubtitlePath),
		zap.Bool("single_stage", singleStage))
	return job.SaveCheckpoint(ctx, queue.StageTranscribed)
}

// reuseSummary states, for the operator, what the Upgrade did not repeat.
func reuseSummary(kind string, light bool) string {
	switch kind {
	case queue.ReuseTranslatedSubtitle:
		return "the earlier translated subtitle"
	case queue.ReuseTranscription:
		return "the earlier Transcription"
	default:
		if light {
			return "nothing; the new media already carries Chinese subtitles"
		}
		return "nothing; processed fully"
	}
}

func regularFileExists(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}
