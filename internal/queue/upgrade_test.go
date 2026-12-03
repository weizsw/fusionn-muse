package queue

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// seedUpgradeJob inserts a terminal Job that owns claims, without running it.
func seedUpgradeJob(t *testing.T, q *Queue, id, fileName string, status JobStatus, attemptStatus AttemptStatus) *Job {
	t.Helper()
	path := filepath.Join(t.TempDir(), id+".mp4")
	if err := os.WriteFile(path, []byte("media-"+id), 0644); err != nil {
		t.Fatal(err)
	}
	job := NewJob(id, path, fileName, "", "")
	if err := q.store.insertJob(job); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.db.Exec(`UPDATE attempts SET status=?, completed_at=? WHERE id=?`,
		attemptStatus, boolInt(true), job.AttemptID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.db.Exec(`UPDATE jobs SET status=? WHERE id=?`, status, id); err != nil {
		t.Fatal(err)
	}
	stored := q.GetJob(id)
	stored.AttemptID = job.AttemptID // insertJob assigned the first Attempt
	return stored
}

// claimFor claims through the same callbacks a worker installs on a Job.
func claimFor(t *testing.T, q *Queue, jobID string, paths ...string) error {
	t.Helper()
	job := q.GetJob(jobID)
	if job == nil {
		t.Fatalf("job %q is missing", jobID)
	}
	job.artifacts = func(ctx context.Context, claimed *Job, claimable []string) error {
		return q.store.claimArtifacts(ctx, claimed, claimable)
	}
	job.reuseFunc = q.store.saveReuse
	return job.ClaimArtifacts(context.Background(), paths...)
}

// TestUpgradeTakesOverEarlierJobClaims is the MIDA-882 case: a better version
// of the same Video code takes the earlier Job's outputs over.
func TestUpgradeTakesOverEarlierJobClaims(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	root := t.TempDir()
	subtitle := filepath.Join(root, "MIDA-882.srt")
	transcription := filepath.Join(root, "transcriptions", "MIDA-882.srt")
	if err := os.MkdirAll(filepath.Dir(transcription), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{subtitle, transcription} {
		if err := os.WriteFile(path, []byte("earlier subtitle"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	earlier := seedUpgradeJob(t, q, "earlier", "MIDA-882.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET subtitle_path=?, translated_path=? WHERE id=?`,
		transcription, subtitle, earlier.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, earlier.ID, subtitle, transcription); err != nil {
		t.Fatalf("seed earlier claims: %v", err)
	}

	later := seedUpgradeJob(t, q, "later", "MIDA-882-4k.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, subtitle, transcription); err != nil {
		t.Fatalf("upgrade claim = %v, want takeover", err)
	}

	upgraded := q.GetJob(later.ID)
	if !upgraded.IsUpgrade || upgraded.SupersededBy != "" || len(upgraded.UpgradedFrom) != 1 || upgraded.UpgradedFrom[0] != earlier.ID {
		t.Fatalf("upgraded job = %+v, want IsUpgrade with UpgradedFrom [%s]", upgraded, earlier.ID)
	}
	if len(upgraded.EarlierSignatures) != 1 || upgraded.EarlierSignatures[0] != earlier.ContentSignature {
		t.Fatalf("earlier signatures = %v, want [%s]", upgraded.EarlierSignatures, earlier.ContentSignature)
	}
	superseded := q.GetJob(earlier.ID)
	if superseded.SupersededBy != later.ID || superseded.Status != StatusCompleted {
		t.Fatalf("superseded job = %+v, want SupersededBy %s with its own status", superseded, later.ID)
	}
	var owner string
	var conflicted int
	for _, path := range []string{subtitle, transcription} {
		if err := q.store.db.QueryRow(`SELECT job_id, conflicted FROM artifact_claims WHERE path=?`, path).Scan(&owner, &conflicted); err != nil {
			t.Fatal(err)
		}
		if owner != later.ID || conflicted != 0 {
			t.Fatalf("claim %s = (%s, %d), want (%s, 0)", path, owner, conflicted, later.ID)
		}
	}
}

// TestUpgradeAdoptsUnownedHistoricalOutput is the SNOS-321 case: a subtitle
// written before SQLite has no owner and is adopted instead of blocking.
func TestUpgradeAdoptsUnownedHistoricalOutput(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	orphan := filepath.Join(t.TempDir(), "subtitles", "SNOS-321.srt")
	if err := os.MkdirAll(filepath.Dir(orphan), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("historical subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	job := seedUpgradeJob(t, q, "upgrade", "SNOS-321.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, job.ID, orphan); err != nil {
		t.Fatalf("adopting unowned output = %v, want takeover", err)
	}

	upgraded := q.GetJob(job.ID)
	if !upgraded.IsUpgrade {
		t.Fatalf("job = %+v, want IsUpgrade even when only unowned files were adopted", upgraded)
	}
	if len(upgraded.UpgradedFrom) != 0 || len(upgraded.EarlierSignatures) != 0 {
		t.Fatalf("upgraded job = %+v, want no earlier Jobs", upgraded)
	}
	var owner string
	if err := q.store.db.QueryRow(`SELECT job_id FROM artifact_claims WHERE path=?`, orphan).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	if owner != job.ID {
		t.Fatalf("orphan claim owner = %s, want %s", owner, job.ID)
	}
}

// TestUpgradeRejectedWhileEarlierOwnerHasActiveAttempt keeps the no-race rule.
// An interrupted owner is not active, so it may be taken over.
func TestUpgradeRejectedWhileEarlierOwnerHasActiveAttempt(t *testing.T) {
	for _, test := range []struct {
		status AttemptStatus
		active bool
	}{
		{AttemptPending, true}, {AttemptProcessing, true},
		{AttemptCompleted, false}, {AttemptFailed, false}, {AttemptInterrupted, false},
	} {
		t.Run(string(test.status), func(t *testing.T) {
			q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
			defer q.Close()
			output := filepath.Join(t.TempDir(), "MIDA-882.srt")
			if err := os.WriteFile(output, []byte("earlier subtitle"), 0644); err != nil {
				t.Fatal(err)
			}
			earlier := seedUpgradeJob(t, q, "earlier", "MIDA-882.mp4", StatusProcessing, test.status)
			if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, output, earlier.ID); err != nil {
				t.Fatal(err)
			}
			if err := claimFor(t, q, earlier.ID, output); err != nil {
				t.Fatalf("seed earlier claim: %v", err)
			}
			later := seedUpgradeJob(t, q, "later", "MIDA-882-C.mp4", StatusProcessing, AttemptProcessing)
			err := claimFor(t, q, later.ID, output)
			if !test.active {
				if err != nil {
					t.Fatalf("claim over an inactive owner = %v, want takeover", err)
				}
				if got := q.GetJob(earlier.ID); got.SupersededBy != later.ID {
					t.Fatalf("inactive owner was not superseded: %+v", got)
				}
				return
			}
			if !errors.Is(err, ErrArtifactConflict) {
				t.Fatalf("claim with an active owner = %v, want %v", err, ErrArtifactConflict)
			}
			if got := q.GetJob(later.ID); got.IsUpgrade || got.UpgradedFrom != nil {
				t.Fatalf("rejected claim still marked the Job an Upgrade: %+v", got)
			}
			if got := q.GetJob(earlier.ID); got.SupersededBy != "" {
				t.Fatalf("rejected claim still superseded the earlier Job: %+v", got)
			}
			var owner string
			if err := q.store.db.QueryRow(`SELECT job_id FROM artifact_claims WHERE path=?`, output).Scan(&owner); err != nil {
				t.Fatal(err)
			}
			if owner != earlier.ID {
				t.Fatalf("rejected claim moved ownership to %s, want %s", owner, earlier.ID)
			}
		})
	}
}

// TestUpgradeRejectedForNameWithoutVideoCode keeps unrelated same-name files apart.
func TestUpgradeRejectedForNameWithoutVideoCode(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	output := filepath.Join(t.TempDir(), "holiday.mp4")
	if err := os.WriteFile(output, []byte("earlier media"), 0644); err != nil {
		t.Fatal(err)
	}
	earlier := seedUpgradeJob(t, q, "earlier", "holiday-trip.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET processing_path=? WHERE id=?`, output, earlier.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, earlier.ID, output); err != nil {
		t.Fatalf("seed earlier claim: %v", err)
	}
	later := seedUpgradeJob(t, q, "later", "holiday.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, output); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("claim without a Video code = %v, want %v", err, ErrArtifactConflict)
	}
	if got := q.GetJob(earlier.ID); got.SupersededBy != "" {
		t.Fatalf("claim without a Video code superseded the earlier Job: %+v", got)
	}
}

// TestUpgradeRejectedForUnownedFileWithoutVideoCode keeps unrelated existing
// files out of a Job that cannot claim them.
func TestUpgradeRejectedForUnownedFileWithoutVideoCode(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	orphan := filepath.Join(t.TempDir(), "subtitles", "holiday.srt")
	if err := os.MkdirAll(filepath.Dir(orphan), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("unrelated subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	job := seedUpgradeJob(t, q, "job", "holiday.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, job.ID, orphan); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("claim = %v, want %v", err, ErrArtifactConflict)
	}
	if got := q.GetJob(job.ID); got.IsUpgrade {
		t.Fatalf("rejected claim marked the Job an Upgrade: %+v", got)
	}
}

// TestUpgradeTakesOverEveryJobBehindAnAmbiguousPath covers conflicted claims.
func TestUpgradeTakesOverEveryJobBehindAnAmbiguousPath(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	output := filepath.Join(t.TempDir(), "MIDA-882.srt")
	if err := os.WriteFile(output, []byte("shared subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	first := seedUpgradeJob(t, q, "first", "MIDA-882.mp4", StatusCompleted, AttemptCompleted)
	second := seedUpgradeJob(t, q, "second", "MIDA-882-c.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id IN (?,?)`, output, first.ID, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.db.Exec(`INSERT INTO artifact_claims(path, job_id, conflicted) VALUES (?,?,1)`, output, first.ID); err != nil {
		t.Fatal(err)
	}
	later := seedUpgradeJob(t, q, "later", "MIDA-882-4k.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, output); err != nil {
		t.Fatalf("ambiguous claim = %v, want takeover", err)
	}
	for _, id := range []string{first.ID, second.ID} {
		if got := q.GetJob(id); got.SupersededBy != later.ID {
			t.Fatalf("job %s = %+v, want SupersededBy %s", id, got, later.ID)
		}
	}
	if got := q.GetJob(later.ID); len(got.UpgradedFrom) != 2 || len(got.EarlierSignatures) != 2 {
		t.Fatalf("upgraded job = %+v, want both earlier Jobs and their signatures", got)
	}
	var conflicted int
	if err := q.store.db.QueryRow(`SELECT conflicted FROM artifact_claims WHERE path=?`, output).Scan(&conflicted); err != nil {
		t.Fatal(err)
	}
	if conflicted != 0 {
		t.Fatalf("claim stayed ambiguous: conflicted = %d, want 0", conflicted)
	}
}

// TestUpgradeRejectsInheritedAmbiguousClaimWithActiveOwner covers a claim the
// takeover would inherit but never asked for: inactive A owns the conflicting
// media M and an ambiguous subtitle S that active B also records. Taking S
// would race B, so the whole takeover must be rejected.
func TestUpgradeRejectsInheritedAmbiguousClaimWithActiveOwner(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	root := t.TempDir()
	media := filepath.Join(root, "MIDA-882.mp4")
	shared := filepath.Join(root, "MIDA-882.srt")
	for _, path := range []string{media, shared} {
		if err := os.WriteFile(path, []byte("output"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// A is inactive and owns both M and S, with S recorded as ambiguous.
	inactive := seedUpgradeJob(t, q, "inactive", "MIDA-882.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET processing_path=?, translated_path=? WHERE id=?`, media, shared, inactive.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, inactive.ID, media, shared); err != nil {
		t.Fatalf("seed A claims: %v", err)
	}
	// B is active and records S too, but holds no claim row.
	active := seedUpgradeJob(t, q, "active", "MIDA-882-B.mp4", StatusProcessing, AttemptProcessing)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, shared, active.ID); err != nil {
		t.Fatal(err)
	}

	// C asks only for M; S arrives through A's other claims.
	upgrade := seedUpgradeJob(t, q, "upgrade", "MIDA-882-C.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, upgrade.ID, media); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("takeover inheriting S from an active owner = %v, want %v", err, ErrArtifactConflict)
	}

	// Nothing moved: ownership, ambiguity and the supersede link all unchanged.
	assertClaimOwner(t, q, media, inactive.ID)
	assertClaimOwner(t, q, shared, inactive.ID)
	if got := q.GetJob(inactive.ID); got.SupersededBy != "" {
		t.Fatalf("rejected takeover superseded A: %+v", got)
	}
	if got := q.GetJob(active.ID); got.SupersededBy != "" || got.SupersededBy == upgrade.ID {
		t.Fatalf("rejected takeover superseded B: %+v", got)
	}
	if got := q.GetJob(upgrade.ID); got.IsUpgrade || got.UpgradedFrom != nil || got.EarlierSignatures != nil {
		t.Fatalf("rejected takeover marked C an Upgrade: %+v", got)
	}
	assertClaimCount(t, q, upgrade.ID, 0)
	// With B inactive the same takeover succeeds and C ends up owning both.
	if _, err := q.store.db.Exec(`UPDATE attempts SET status=? WHERE job_id=?`, AttemptCompleted, active.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, upgrade.ID, media); err != nil {
		t.Fatalf("takeover with every owner inactive = %v, want takeover", err)
	}
	assertClaimOwner(t, q, media, upgrade.ID)
	assertClaimOwner(t, q, shared, upgrade.ID)
	for _, id := range []string{inactive.ID, active.ID} {
		if got := q.GetJob(id); got.SupersededBy != upgrade.ID {
			t.Fatalf("job %s was not superseded: %+v", id, got)
		}
	}
}

func assertClaimOwner(t *testing.T, q *Queue, path, jobID string) {
	t.Helper()
	var owner string
	var conflicted int
	if err := q.store.db.QueryRow(`SELECT job_id, conflicted FROM artifact_claims WHERE path=?`, path).Scan(&owner, &conflicted); err != nil {
		t.Fatalf("claim %s: %v", path, err)
	}
	if owner != jobID || conflicted != 0 {
		t.Fatalf("claim %s = (%s, %d), want (%s, 0)", path, owner, conflicted, jobID)
	}
}

// TestSupersededJobRetainsNoClaims covers the light and changed-language-suffix
// cases, where the Upgrade claims fewer paths than the earlier heavy Job owned.
func TestSupersededJobRetainsNoClaims(t *testing.T) {
	for _, test := range []struct {
		name    string
		light   bool
		earlier []string // the earlier Job's recorded outputs
		claimed []string // what the Upgrade claims
	}{
		{"light upgrade", true,
			[]string{"processing/MIDA-882.mp4", "transcriptions/MIDA-882.srt", "subtitles/MIDA-882.zh.srt"},
			[]string{"processing/MIDA-882.mp4", "scraping/MIDA-882.mp4"}},
		{"new language suffix", false,
			[]string{"transcriptions/MIDA-882.srt", "subtitles/MIDA-882.zh.srt"},
			[]string{"transcriptions/MIDA-882.srt", "subtitles/MIDA-882.en.srt"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
			defer q.Close()
			root := t.TempDir()
			absolute := func(paths []string) []string {
				absolute := make([]string, 0, len(paths))
				for _, path := range paths {
					absolute = append(absolute, filepath.Join(root, path))
				}
				return absolute
			}
			earlierOutputs, upgradeClaims := absolute(test.earlier), absolute(test.claimed)
			for _, path := range append(append([]string{}, earlierOutputs...), upgradeClaims...) {
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("output"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			earlier := seedUpgradeJob(t, q, "earlier", "MIDA-882.mp4", StatusCompleted, AttemptCompleted)
			if _, err := q.store.db.Exec(`UPDATE jobs SET staging_path=?, processing_path=?, subtitle_path=?, translated_path=? WHERE id=?`,
				earlierOutputs[0], earlierOutputs[0], earlierOutputs[1], earlierOutputs[len(earlierOutputs)-1], earlier.ID); err != nil {
				t.Fatal(err)
			}
			if err := claimFor(t, q, earlier.ID, earlierOutputs...); err != nil {
				t.Fatalf("seed earlier claims: %v", err)
			}
			assertClaimCount(t, q, earlier.ID, len(earlierOutputs))

			upgrade := seedUpgradeJob(t, q, "upgrade", "MIDA-882-C.mp4", StatusProcessing, AttemptProcessing)
			if _, err := q.store.db.Exec(`UPDATE jobs SET is_light=? WHERE id=?`, boolInt(test.light), upgrade.ID); err != nil {
				t.Fatal(err)
			}
			if err := claimFor(t, q, upgrade.ID, upgradeClaims...); err != nil {
				t.Fatalf("upgrade claim = %v, want takeover", err)
			}
			if got := q.GetJob(earlier.ID); got.SupersededBy != upgrade.ID {
				t.Fatalf("superseded job = %+v", got)
			}
			// CONTEXT.md: a Superseded Job no longer owns any output.
			assertClaimCount(t, q, earlier.ID, 0)
			// Every output the earlier Job held now belongs to the Upgrade, on top
			// of what the Upgrade claimed for itself.
			assertClaimCount(t, q, upgrade.ID, len(unique(append(append([]string{}, earlierOutputs...), upgradeClaims...))))
		})
	}
}

func unique(values []string) []string {
	seen := make(map[string]bool, len(values))
	unique := values[:0]
	for _, value := range values {
		if seen[value] {
			continue
		}
		seen[value] = true
		unique = append(unique, value)
	}
	return unique
}

// TestStaleOwnAmbiguityIsClearedWithoutBecomingAnUpgrade covers a conflicted row
// the Job already owns: there is nothing to take over, so the ambiguity is
// cleared but the Job is not marked an Upgrade.
func TestStaleOwnAmbiguityIsClearedWithoutBecomingAnUpgrade(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	output := filepath.Join(t.TempDir(), "MIDA-882.srt")
	if err := os.WriteFile(output, []byte("own subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	job := seedUpgradeJob(t, q, "job", "MIDA-882.mp4", StatusProcessing, AttemptProcessing)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, output, job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.db.Exec(`INSERT INTO artifact_claims(path, job_id, conflicted) VALUES (?,?,1)`, output, job.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, job.ID, output); err != nil {
		t.Fatalf("clearing an owned ambiguity = %v, want success", err)
	}
	assertClaimOwner(t, q, output, job.ID)
	if got := q.GetJob(job.ID); got.IsUpgrade || got.UpgradedFrom != nil || got.EarlierSignatures != nil {
		t.Fatalf("nothing was taken over, so the Job is not an Upgrade: %+v", got)
	}
}

// TestUpgradeTakeoverIsAtomicAcrossPaths proves a rejected batch writes nothing
// even when another path in the same batch was adoptable.
func TestUpgradeTakeoverIsAtomicAcrossPaths(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	root := t.TempDir()
	owned := filepath.Join(root, "shared", "MIDA-882.srt")
	adoptable := filepath.Join(root, "shared", "MIDA-882.ass")
	if err := os.MkdirAll(filepath.Dir(owned), 0755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{owned, adoptable} {
		if err := os.WriteFile(path, []byte("earlier output"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	active := seedUpgradeJob(t, q, "active", "MIDA-882.mp4", StatusProcessing, AttemptProcessing)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, owned, active.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, active.ID, owned); err != nil {
		t.Fatalf("seed active claim: %v", err)
	}

	later := seedUpgradeJob(t, q, "later", "MIDA-882-C.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, owned, adoptable); !errors.Is(err, ErrArtifactConflict) {
		t.Fatalf("mixed batch = %v, want %v", err, ErrArtifactConflict)
	}

	var count int
	if err := q.store.db.QueryRow(`SELECT COUNT(*) FROM artifact_claims WHERE path=?`, adoptable).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("rejected batch adopted %s", adoptable)
	}
	if got := q.GetJob(later.ID); got.IsUpgrade || got.UpgradedFrom != nil || got.EarlierSignatures != nil {
		t.Fatalf("rejected batch marked the Job an Upgrade: %+v", got)
	}
	if got := q.GetJob(active.ID); got.SupersededBy != "" {
		t.Fatalf("rejected batch superseded the active Job: %+v", got)
	}
}

// TestReclaimAfterTakeoverIsIdempotentAndClearsReuse covers a later Attempt of
// the Upgrade re-claiming the same paths it already owns.
func TestReclaimAfterTakeoverIsIdempotentAndClearsReuse(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	output := filepath.Join(t.TempDir(), "SNOS-411.srt")
	if err := os.WriteFile(output, []byte("earlier subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	earlier := seedUpgradeJob(t, q, "earlier", "SNOS-411.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, output, earlier.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, earlier.ID, output); err != nil {
		t.Fatal(err)
	}
	later := seedUpgradeJob(t, q, "later", "SNOS-411-C.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, output); err != nil {
		t.Fatalf("upgrade claim = %v, want takeover", err)
	}
	running := q.GetJob(later.ID)
	running.reuseFunc = q.store.saveReuse
	if err := running.RecordReuse(context.Background(), ReuseTranslatedSubtitle); err != nil {
		t.Fatal(err)
	}
	if got := q.GetJob(later.ID); got.Reuse != ReuseTranslatedSubtitle {
		t.Fatalf("reuse = %q, want %q", got.Reuse, ReuseTranslatedSubtitle)
	}

	// A plain re-claim adds nothing and keeps the decision.
	if err := claimFor(t, q, later.ID, output); err != nil {
		t.Fatalf("reclaim of an owned path = %v, want success", err)
	}
	if got := q.GetJob(later.ID); got.Reuse != ReuseTranslatedSubtitle || len(got.UpgradedFrom) != 1 {
		t.Fatalf("reclaim changed the Job: %+v", got)
	}
	assertClaimCount(t, q, later.ID, 1)
}

func assertClaimCount(t *testing.T, q *Queue, jobID string, want int) {
	t.Helper()
	var count int
	if err := q.store.db.QueryRow(`SELECT COUNT(*) FROM artifact_claims WHERE job_id=?`, jobID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("claim rows for %s = %d, want %d", jobID, count, want)
	}
}

// TestUpgradeTakeoverSurvivesRestart proves the links are durable.
func TestUpgradeTakeoverSurvivesRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	q, err := Open(dbPath, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "SNOS-321.srt")
	if err := os.WriteFile(output, []byte("historical subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	earlier := seedUpgradeJob(t, q, "earlier", "SNOS-321.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, output, earlier.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, earlier.ID, output); err != nil {
		t.Fatal(err)
	}
	later := seedUpgradeJob(t, q, "later", "SNOS-321-uncensored.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, output); err != nil {
		t.Fatalf("upgrade claim = %v, want takeover", err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dbPath, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	upgraded := reopened.GetJob(later.ID)
	if !upgraded.IsUpgrade || len(upgraded.UpgradedFrom) != 1 || upgraded.UpgradedFrom[0] != earlier.ID {
		t.Fatalf("reopened upgrade = %+v", upgraded)
	}
	if len(upgraded.EarlierSignatures) != 1 || upgraded.EarlierSignatures[0] != earlier.ContentSignature {
		t.Fatalf("reopened signatures = %v, want [%s]", upgraded.EarlierSignatures, earlier.ContentSignature)
	}
	if got := reopened.GetJob(earlier.ID); got.SupersededBy != later.ID {
		t.Fatalf("reopened superseded job = %+v", got)
	}
}

// TestClaimedPathsCoversInheritedAndAdoptedOutputs covers what the processor
// uses to pick an earlier published artifact: exact ownership, not name grammar.
func TestClaimedPathsCoversInheritedAndAdoptedOutputs(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	root := t.TempDir()
	inherited := filepath.Join(root, "subtitles", "MIDA-882.zh.srt")
	adopted := filepath.Join(root, "subtitles", "MIDA-882.ass")
	for _, path := range []string{inherited, adopted} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("earlier output"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	earlier := seedUpgradeJob(t, q, "earlier", "MIDA-882.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET translated_path=? WHERE id=?`, inherited, earlier.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, earlier.ID, inherited); err != nil {
		t.Fatal(err)
	}
	upgrade := seedUpgradeJob(t, q, "upgrade", "MIDA-882-C.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, upgrade.ID, inherited, adopted); err != nil {
		t.Fatalf("upgrade claim = %v, want takeover", err)
	}

	running := q.GetJob(upgrade.ID)
	running.claims = q.store.claimedPaths
	paths, err := running.ClaimedPaths(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// Exactly the inherited claim and the adopted file, nothing else.
	if len(paths) != 2 || !slices.Contains(paths, inherited) || !slices.Contains(paths, adopted) {
		t.Fatalf("ClaimedPaths = %v, want %s and %s", paths, inherited, adopted)
	}
	if !slices.IsSorted(paths) {
		t.Fatalf("ClaimedPaths is not sorted: %v", paths)
	}

	// A foreign owner's claim never appears, so it cannot be bypassed.
	foreign := filepath.Join(root, "subtitles", "MIDA-882.part2.srt")
	if err := os.WriteFile(foreign, []byte("another output"), 0644); err != nil {
		t.Fatal(err)
	}
	other := seedUpgradeJob(t, q, "other", "MIDA-882.part2.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, other.ID, foreign); err != nil {
		t.Fatal(err)
	}
	paths, err = running.ClaimedPaths(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if path == foreign {
			t.Fatalf("ClaimedPaths exposed a foreign claim: %v", paths)
		}
	}
}

// TestClaimedPathsIsEmptyForStandaloneAndUnclaimedJobs keeps the API a safe
// no-op outside durable processing.
func TestClaimedPathsIsEmptyForStandaloneAndUnclaimedJobs(t *testing.T) {
	standalone := NewJob("standalone", "/missing/MIDA-882.mp4", "MIDA-882.mp4", "", "")
	paths, err := standalone.ClaimedPaths(context.Background())
	if err != nil || len(paths) != 0 {
		t.Fatalf("standalone ClaimedPaths = (%v, %v), want empty", paths, err)
	}

	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	job := seedUpgradeJob(t, q, "job", "MIDA-882.mp4", StatusProcessing, AttemptProcessing)
	running := q.GetJob(job.ID)
	running.claims = q.store.claimedPaths
	paths, err = running.ClaimedPaths(context.Background())
	if err != nil || len(paths) != 0 {
		t.Fatalf("unclaimed ClaimedPaths = (%v, %v), want empty", paths, err)
	}
}

// TestRecordReusePersistsKindAndAdoptedPathsTogether covers a crash right after
// RecordReuse: the reuse kind and the paths it names must already be durable, so
// a resumed Attempt never has to guess them from configuration.
func TestRecordReusePersistsKindAndAdoptedPathsTogether(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	q, err := Open(dbPath, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	adopted, transcription := filepath.Join(root, "subtitles", "MIDA-882.zh.srt"), filepath.Join(root, "transcriptions", "MIDA-882.srt")
	for _, path := range []string{adopted, transcription} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("adopted"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	job := seedUpgradeJob(t, q, "job", "MIDA-882.mp4", StatusProcessing, AttemptProcessing)
	running := q.GetJob(job.ID)
	running.TranslatedPath, running.SubtitlePath = adopted, transcription
	running.reuseFunc = q.store.saveReuse
	if err := running.RecordReuse(context.Background(), ReuseTranslatedSubtitle); err != nil {
		t.Fatal(err)
	}

	// Read the durable row straight from the database: no stage, checkpoint or
	// attempt write has happened since RecordReuse.
	var reuse, storedTranslated, storedSubtitle string
	if err := q.store.db.QueryRow(`SELECT reuse, translated_path, subtitle_path FROM jobs WHERE id=?`, job.ID).
		Scan(&reuse, &storedTranslated, &storedSubtitle); err != nil {
		t.Fatal(err)
	}
	if reuse != ReuseTranslatedSubtitle || storedTranslated != adopted || storedSubtitle != transcription {
		t.Fatalf("durable reuse=(%q,%q,%q), want (%q,%q,%q)", reuse, storedTranslated, storedSubtitle,
			ReuseTranslatedSubtitle, adopted, transcription)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	// A reopened store must report all three, so a changed language suffix cannot
	// repoint the Job at a file that was never adopted.
	reopened, err := Open(dbPath, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got := reopened.GetJob(job.ID)
	if got.Reuse != ReuseTranslatedSubtitle || got.TranslatedPath != adopted || got.SubtitlePath != transcription {
		t.Fatalf("reopened job = (%q,%q,%q)", got.Reuse, got.TranslatedPath, got.SubtitlePath)
	}
}

// TestRecordReuseSurvivesStageHandoffAndRestart keeps the reuse decision
// durable without re-deriving it from the filesystem.
func TestRecordReuseSurvivesStageHandoffAndRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "state.db")
	q, err := Open(dbPath, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	job := seedUpgradeJob(t, q, "job", "SNO-001.mp4", StatusProcessing, AttemptProcessing)
	running := q.GetJob(job.ID)
	running.AttemptID, running.reuseFunc = job.AttemptID, q.store.saveReuse
	if err := running.RecordReuse(context.Background(), ReuseTranscription); err != nil {
		t.Fatal(err)
	}
	if err := q.store.handoff(running, StageTranslating); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dbPath, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.GetJob(job.ID); got.Reuse != ReuseTranscription {
		t.Fatalf("reuse after restart = %q, want %q", got.Reuse, ReuseTranscription)
	}
}
