package queue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/fusionn-muse/internal/mediaintake"
)

var (
	ErrArtifactConflict    = errors.New("artifact conflict")
	ErrArtifactUnavailable = errors.New("artifact unavailable")
)

// ValidateMedia checks the actual artifact, not just a recorded checkpoint.
func (j *Job) ValidateMedia(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrArtifactUnavailable, path, err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("%w: media must be a nonempty regular file: %s", ErrArtifactUnavailable, path)
	}
	if j.ContentSignature != "" && fileSignature(path) != j.ContentSignature {
		return fmt.Errorf("%w: media identity changed: %s", ErrArtifactConflict, path)
	}
	return nil
}

const artifactSchema = `CREATE TABLE IF NOT EXISTS artifact_claims (
	path TEXT PRIMARY KEY,
	job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
	conflicted INTEGER NOT NULL DEFAULT 0
);`

// ClaimArtifacts reserves output paths before any file mutation. A claim is
// ownership, not a successful Stage checkpoint or a copy of subtitle content.
func (j *Job) ClaimArtifacts(ctx context.Context, paths ...string) error {
	if j.artifacts == nil {
		return nil // Standalone, non-durable processing, like SaveCheckpoint.
	}
	return j.artifacts(ctx, j, paths)
}

func (s *store) claimArtifacts(ctx context.Context, job *Job, paths []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	persisted, err := queryJob(tx, job.ID)
	if err != nil {
		return err
	}
	if err := claimArtifactsTx(ctx, tx, persisted, paths, true); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// The processor holds this Job value, so the takeover outcome must reach it.
	job.IsUpgrade, job.UpgradedFrom = persisted.IsUpgrade, persisted.UpgradedFrom
	job.SupersededBy, job.EarlierSignatures = persisted.SupersededBy, persisted.EarlierSignatures
	job.Reuse = persisted.Reuse
	return nil
}

// claimConflict is one path the Job cannot keep as it stands.
type claimConflict struct {
	path    string
	claimed bool   // a claim row exists and owner names its Job
	owner   string // the claim row's Job
	reason  string // today's rejection text, without the sentinel
}

func (c claimConflict) err() error { return fmt.Errorf("%w: %s", ErrArtifactConflict, c.reason) }

// claimArtifactsTx keeps today's rules unless an Upgrade may take the paths
// over. A naming repair (allowUpgrade false) never takes another Job's outputs.
func claimArtifactsTx(ctx context.Context, tx *sql.Tx, persisted *Job, paths []string, allowUpgrade bool) error {
	var conflicts []claimConflict
	var fresh []string
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		path, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if seen[path] {
			continue
		}
		seen[path] = true
		conflict, needsClaim, err := inspectClaim(ctx, tx, persisted, path)
		if err != nil {
			return err
		}
		if conflict != nil {
			conflicts = append(conflicts, *conflict)
		}
		if needsClaim {
			fresh = append(fresh, path)
		}
	}
	if len(conflicts) == 0 {
		return insertClaims(ctx, tx, persisted.ID, fresh)
	}
	if !allowUpgrade {
		return conflicts[0].err()
	}
	return takeoverArtifacts(ctx, tx, persisted, conflicts, fresh)
}

// inspectClaim reports the conflict at path, if any, and whether path still
// needs a claim row of its own.
func inspectClaim(ctx context.Context, tx *sql.Tx, persisted *Job, path string) (*claimConflict, bool, error) {
	var owner string
	var conflicted int
	err := tx.QueryRowContext(ctx, `SELECT job_id, conflicted FROM artifact_claims WHERE path=?`, path).Scan(&owner, &conflicted)
	switch {
	case err == nil && owner == persisted.ID && conflicted == 0:
		return nil, false, nil
	case err == nil:
		return &claimConflict{path: path, claimed: true, owner: owner,
			reason: fmt.Sprintf("%s belongs to another or ambiguous Job", path)}, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return nil, false, err
	}
	if _, err := os.Lstat(path); err == nil {
		known, err := recordedPath(persisted, path)
		if err != nil {
			return nil, false, err
		}
		if known {
			return nil, true, nil
		}
		return &claimConflict{path: path,
			reason: fmt.Sprintf("%s has no recorded Job ownership", path)}, false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, fmt.Errorf("%w: %s: %w", ErrArtifactUnavailable, path, err)
	}
	return nil, true, nil
}

// recordedPath reports whether path is one of the Job's own recorded outputs.
func recordedPath(job *Job, path string) (bool, error) {
	for _, recorded := range []string{job.StagingPath, job.ProcessingPath, job.SubtitlePath, job.TranslatedPath} {
		if recorded == "" {
			continue
		}
		absolute, err := filepath.Abs(recorded)
		if err != nil {
			return false, err
		}
		if absolute == path {
			return true, nil
		}
	}
	return false, nil
}

// takeoverArtifacts adopts every conflicting path and supersedes every earlier
// owner in the caller's transaction, or rejects the claims unchanged. Because a
// Superseded Job ends up owning nothing, the path set grows to every claim the
// superseded Jobs hold, and each inherited path pulls in its own owners before
// the Active Attempt check.
func takeoverArtifacts(ctx context.Context, tx *sql.Tx, persisted *Job, conflicts []claimConflict, fresh []string) error {
	if _, ok := mediaintake.ExtractVideoCode(mediaintake.CleanVideoFilename(persisted.FileName)); !ok {
		return conflicts[0].err()
	}
	closure, err := takeoverClosure(ctx, tx, persisted.ID, conflicts)
	if err != nil {
		return err
	}
	// A takeover needs something to take over: an earlier owner, or an unowned
	// file adopted as an earlier result. Otherwise only this Job's own stale
	// ambiguity is cleared and it does not become an Upgrade.
	adopting := slices.ContainsFunc(conflicts, func(c claimConflict) bool { return !c.claimed })
	if len(closure.owners) == 0 && !adopting {
		for _, conflict := range conflicts {
			if _, err := tx.ExecContext(ctx, `UPDATE artifact_claims SET conflicted=0 WHERE path=? AND job_id=?`,
				conflict.path, persisted.ID); err != nil {
				return err
			}
		}
		return insertClaims(ctx, tx, persisted.ID, fresh)
	}
	for _, id := range closure.owners {
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM attempts WHERE job_id=? AND status IN (?,?)`,
			id, AttemptPending, AttemptProcessing).Scan(&active); err != nil {
			return err
		}
		if active > 0 {
			return conflicts[0].err()
		}
	}
	now := time.Now().UnixNano()
	from := append([]string(nil), persisted.UpgradedFrom...)
	signatures := append([]string(nil), persisted.EarlierSignatures...)
	for _, id := range closure.owners {
		var signature string
		if err := tx.QueryRowContext(ctx, `SELECT content_signature FROM jobs WHERE id=?`, id).Scan(&signature); err != nil {
			return err
		}
		if signature != "" {
			signatures = append(signatures, signature)
		}
		if !slices.Contains(from, id) {
			from = append(from, id)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET superseded_by=?, updated_at=? WHERE id=?`, persisted.ID, now, id); err != nil {
			return err
		}
	}
	// A Superseded Job no longer owns any output, so every claim it held moves
	// here, not only the paths this claim asked for.
	if err := moveOwnerClaims(ctx, tx, persisted.ID, closure.owners); err != nil {
		return err
	}
	for _, conflict := range conflicts {
		if conflict.claimed {
			// Cross-owner claims already moved with their owner; this clears an
			// ambiguity recorded against this Job's own row.
			if _, err := tx.ExecContext(ctx, `UPDATE artifact_claims SET conflicted=0 WHERE path=? AND job_id=?`, conflict.path, persisted.ID); err != nil {
				return err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_claims(path, job_id) VALUES (?,?)`, conflict.path, persisted.ID); err != nil {
			return err
		}
	}
	// A fresh takeover must re-decide what it reuses, so an earlier decision
	// from a previous Attempt never survives it.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET is_upgrade=1, upgraded_from=?, earlier_signatures=?, reuse='', updated_at=? WHERE id=?`,
		encodeList(from), encodeList(signatures), now, persisted.ID); err != nil {
		return err
	}
	persisted.IsUpgrade, persisted.UpgradedFrom, persisted.EarlierSignatures, persisted.Reuse = true, from, signatures, ""
	return insertClaims(ctx, tx, persisted.ID, fresh)
}

// moveOwnerClaims transfers every claim the superseded Jobs still hold, so none
// of them retains an output after the takeover.
func moveOwnerClaims(ctx context.Context, tx *sql.Tx, newOwner string, owners []string) error {
	for _, owner := range owners {
		if _, err := tx.ExecContext(ctx, `UPDATE artifact_claims SET job_id=?, conflicted=0 WHERE job_id=?`, newOwner, owner); err != nil {
			return err
		}
	}
	return nil
}

// takeoverClosure is every earlier Job the takeover supersedes, reached from the
// conflicting paths through claims and recorded outputs. It grows until no new
// Job or path appears, so an ambiguous path inherited from an earlier Job
// cannot hide an owner that would need its own check.
type artifactClosure struct {
	owners []string
	paths  []string
}

func takeoverClosure(ctx context.Context, tx *sql.Tx, self string, conflicts []claimConflict) (artifactClosure, error) {
	closure := artifactClosure{owners: []string{}}
	owners := map[string]bool{self: true}
	paths := make(map[string]bool, len(conflicts))
	for _, conflict := range conflicts {
		paths[conflict.path] = true
		closure.paths = append(closure.paths, conflict.path)
		if conflict.claimed && !owners[conflict.owner] {
			owners[conflict.owner] = true
			closure.owners = append(closure.owners, conflict.owner)
		}
	}
	recorded, err := recordedOutputs(ctx, tx)
	if err != nil {
		return closure, err
	}
	for changed := true; changed; {
		changed = false
		// Every Job whose recorded output is a path in the set is an owner.
		for id, outputs := range recorded {
			if owners[id] {
				continue
			}
			matched, err := recordsAnyPath(outputs, closure.paths)
			if err != nil {
				return closure, err
			}
			if matched {
				owners[id] = true
				closure.owners = append(closure.owners, id)
				changed = true
			}
		}
		// Every claim an owner holds joins the set, which may pull in the Job
		// that also records that path, so the loop runs again.
		for _, owner := range closure.owners {
			inherited, err := ownerClaimPaths(ctx, tx, owner, paths)
			if err != nil {
				return closure, err
			}
			if len(inherited) > 0 {
				closure.paths = append(closure.paths, inherited...)
				changed = true
			}
		}
	}
	return closure, nil
}

// ownerClaimPaths adds a Job's claim paths that the closure did not hold yet.
func ownerClaimPaths(ctx context.Context, tx *sql.Tx, owner string, known map[string]bool) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT path FROM artifact_claims WHERE job_id=? ORDER BY path`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var inherited []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		if known[path] {
			continue
		}
		known[path] = true
		inherited = append(inherited, path)
	}
	return inherited, rows.Err()
}

// recordedOutputs reads every Job's own recorded output paths, keyed by Job ID.
func recordedOutputs(ctx context.Context, tx *sql.Tx) (map[string][]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, staging_path, processing_path, subtitle_path, translated_path FROM jobs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recorded := map[string][]string{}
	for rows.Next() {
		var id, staging, processing, subtitle, translated string
		if err := rows.Scan(&id, &staging, &processing, &subtitle, &translated); err != nil {
			return nil, err
		}
		recorded[id] = []string{staging, processing, subtitle, translated}
	}
	return recorded, rows.Err()
}

func recordsAnyPath(recorded, conflicts []string) (bool, error) {
	for _, path := range recorded {
		if path == "" {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return false, err
		}
		for _, conflict := range conflicts {
			if absolute == conflict {
				return true, nil
			}
		}
	}
	return false, nil
}

func insertClaims(ctx context.Context, tx *sql.Tx, jobID string, paths []string) error {
	for _, path := range paths {
		if _, err := tx.ExecContext(ctx, `INSERT INTO artifact_claims(path, job_id) VALUES (?,?)`, path, jobID); err != nil {
			return err
		}
	}
	return nil
}

// ClaimedPaths returns every absolute path this Job owns, sorted. A takeover
// moves every earlier owner's claims here, so these are also the earlier
// versions' outputs plus any unowned file the Job adopted. The processor uses
// them to pick an earlier published artifact instead of guessing names.
func (j *Job) ClaimedPaths(ctx context.Context) ([]string, error) {
	if j.claims == nil {
		return nil, nil // Standalone, non-durable processing, like ClaimArtifacts.
	}
	return j.claims(ctx, j.ID)
}

func (s *store) claimedPaths(ctx context.Context, jobID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM artifact_claims WHERE job_id=? ORDER BY path`, jobID)
	if err != nil {
		return nil, fmt.Errorf("read artifact claims: %w", err)
	}
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, rows.Err()
}

// saveReuse persists the reuse decision and the adopted paths in one statement,
// so a crash right after it cannot leave the kind without the path it names.
func (s *store) saveReuse(ctx context.Context, job *Job, kind string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE jobs SET reuse=?, translated_path=?, subtitle_path=?, updated_at=? WHERE id=?`,
		kind, job.TranslatedPath, job.SubtitlePath, time.Now().UnixNano(), job.ID); err != nil {
		return fmt.Errorf("persist artifact reuse: %w", err)
	}
	return nil
}
