package queue

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// supersededPair builds an Upgrade that supersedes one earlier Job and returns
// both persisted Jobs.
func supersededPair(t *testing.T, q *Queue) (*Job, *Job) {
	t.Helper()
	output := filepath.Join(t.TempDir(), "SNOS-411.srt")
	if err := os.WriteFile(output, []byte("earlier subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	earlier := seedUpgradeJob(t, q, "earlier", "SNOS-411.mp4", StatusCompleted, AttemptCompleted)
	if _, err := q.store.db.Exec(`UPDATE jobs SET subtitle_path=? WHERE id=?`, output, earlier.ID); err != nil {
		t.Fatal(err)
	}
	if err := claimFor(t, q, earlier.ID, output); err != nil {
		t.Fatal(err)
	}
	later := seedUpgradeJob(t, q, "later", "SNOS-411-C.mp4", StatusProcessing, AttemptProcessing)
	if err := claimFor(t, q, later.ID, output); err != nil {
		t.Fatalf("upgrade claim = %v, want takeover", err)
	}
	return q.GetJob(earlier.ID), q.GetJob(later.ID)
}

// TestSupersededJobRejectsEveryTaskAction covers single and bulk actions.
func TestSupersededJobRejectsEveryTaskAction(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	q.Start()
	defer q.Close()
	superseded, upgrade := supersededPair(t, q)

	for _, action := range []TaskAction{{Action: "retry"}, {Action: "resume"}, {Action: "retranslate"}, {Action: "retry", OutputName: "other.mp4"}} {
		if _, err := q.ExecuteTaskAction(context.Background(), "job", superseded.ID, action); !errors.Is(err, ErrInvalidAction) {
			t.Fatalf("%s on a Superseded Job = %v, want %v", action.Action, err, ErrInvalidAction)
		}
	}
	if _, err := q.ExecuteBulkTaskAction(context.Background(), BulkTaskAction{Action: "retry"}); err != nil {
		t.Fatal(err)
	}
	for _, target := range []struct {
		action func(string) error
	}{{q.Retry}, {q.Resume}, {q.Retranslate}} {
		if err := target.action(superseded.ID); !errors.Is(err, ErrInvalidAction) {
			t.Fatalf("direct action on a Superseded Job = %v, want %v", err, ErrInvalidAction)
		}
	}
	var attempts int
	if err := q.store.db.QueryRow(`SELECT COUNT(*) FROM attempts WHERE job_id=?`, superseded.ID).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("Superseded Job attempts = %d, want only its original Attempt", attempts)
	}
	// The Upgrade itself still accepts its own recovery actions.
	if got := q.GetJob(upgrade.ID); got.SupersededBy != "" {
		t.Fatalf("upgrade was marked superseded: %+v", got)
	}
}

// TestSupersededJobDetailExposesUpgradeLinks covers the task detail fields.
func TestSupersededJobDetailExposesUpgradeLinks(t *testing.T) {
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	defer q.Close()
	superseded, upgrade := supersededPair(t, q)

	detail, err := q.GetTaskDetail(context.Background(), "job", upgrade.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if got := detail.Job; !got.IsUpgrade || len(got.UpgradedFrom) != 1 || got.UpgradedFrom[0] != superseded.ID {
		t.Fatalf("upgrade detail = %+v", got)
	}
	if len(detail.AllowedActions) != 0 {
		t.Fatalf("upgrade allowed_actions = %v, want none while processing", detail.AllowedActions)
	}

	old, err := q.GetTaskDetail(context.Background(), "job", superseded.ID, "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if old.Job.SupersededBy != upgrade.ID {
		t.Fatalf("superseded detail = %+v, want superseded_by %s", old.Job, upgrade.ID)
	}
	if len(old.AllowedActions) != 0 || old.CanChangeOutputName {
		t.Fatalf("superseded detail offers actions %v / rename %v", old.AllowedActions, old.CanChangeOutputName)
	}
}

// TestDuplicateSubmissionOfSupersededContentKeepsResolvingToIt verifies that a
// same-content resubmission stays a Duplicate submission and never replaces the
// Upgrade.
func TestDuplicateSubmissionOfSupersededContentKeepsResolvingToIt(t *testing.T) {
	root := t.TempDir()
	media := filepath.Join(root, "SNOS-411.mp4")
	if err := os.WriteFile(media, []byte("earlier media"), 0644); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "SNOS-411.srt")
	if err := os.WriteFile(output, []byte("earlier subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	q := New(processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	q.Start()
	defer q.Close()
	if err := q.Accept(NewJob("earlier", media, "SNOS-411.mp4", "", "")); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, q, "earlier", StatusCompleted)
	if err := claimFor(t, q, "earlier", output); err != nil {
		t.Fatal(err)
	}

	better := filepath.Join(root, "better", "SNOS-411.mp4")
	if err := os.MkdirAll(filepath.Dir(better), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(better, []byte("better media"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := q.Accept(NewJob("later", better, "SNOS-411.mp4", "", "")); err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, q, "later", StatusCompleted)
	if err := claimFor(t, q, "later", output); err != nil {
		t.Fatalf("upgrade claim = %v, want takeover", err)
	}
	if got := q.GetJob("earlier"); got.SupersededBy != "later" {
		t.Fatalf("earlier job = %+v, want SupersededBy later", got)
	}

	// The Superseded Job's own content resolves to that Job again.
	err := q.Accept(NewJob("resubmission", media, "SNOS-411.mp4", "", ""))
	var conflict *ConflictError
	if !errors.Is(err, ErrDuplicateMedia) || !errors.As(err, &conflict) || conflict.JobID != "earlier" {
		t.Fatalf("duplicate submission = %#v, want ConflictError for earlier", err)
	}
	var attempts int
	if err := q.store.db.QueryRow(`SELECT COUNT(*) FROM attempts WHERE job_id=?`, "earlier").Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if attempts != 1 {
		t.Fatalf("Superseded Job attempts = %d, want 1", attempts)
	}
	if got := q.GetJob("later"); !got.IsUpgrade || got.SupersededBy != "" {
		t.Fatalf("duplicate submission downgraded the upgrade: %+v", got)
	}
}

// planningProcessor is a Processor that can also plan output paths, which is
// what makes a naming repair possible at all.
type planningProcessor struct{ root string }

func (p planningProcessor) Process(context.Context, *Job) error { return nil }

func (p planningProcessor) PlanOutputPaths(job *Job, _, name string) ([]string, error) {
	return []string{filepath.Join(p.root, name), filepath.Join(p.root, "subtitles", name)}, nil
}

// TestNamingRepairRejectedAfterReuseAdoption covers a failed Upgrade that had
// already adopted reusable work: renaming would detach the adopted artifact, so
// the repair must be rejected and nothing may move.
func TestNamingRepairRejectedAfterReuseAdoption(t *testing.T) {
	for _, reuse := range []string{ReuseTranslatedSubtitle, ReuseTranscription} {
		t.Run(reuse, func(t *testing.T) {
			root := t.TempDir()
			q := New(planningProcessor{root: root}, 1, 0)
			q.Start()
			defer q.Close()
			output := filepath.Join(root, "SNOS-411.srt")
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
			upgrade := seedUpgradeJob(t, q, "upgrade", "SNOS-411-C.mp4", StatusFailed, AttemptFailed)
			if err := claimFor(t, q, upgrade.ID, output); err != nil {
				t.Fatalf("upgrade claim = %v, want takeover", err)
			}
			running := q.GetJob(upgrade.ID)
			running.reuseFunc = q.store.saveReuse
			if err := running.RecordReuse(context.Background(), reuse); err != nil {
				t.Fatal(err)
			}

			// A name whose cleaned form survives safeOutputName, so only the reuse
			// guard can reject the repair.
			const renamed = "SNOS-412.mp4"
			detail, err := q.GetTaskDetail(context.Background(), "job", upgrade.ID, "", 50)
			if err != nil {
				t.Fatal(err)
			}
			if detail.CanChangeOutputName {
				t.Fatalf("detail offered a naming repair to a failed Upgrade that adopted %s", reuse)
			}
			if _, err := q.ExecuteTaskAction(context.Background(), "job", upgrade.ID,
				TaskAction{Action: "retry", OutputName: renamed}); !errors.Is(err, ErrInvalidTaskAction) {
				t.Fatalf("naming repair = %v, want %v", err, ErrInvalidTaskAction)
			}

			// Nothing detached: the adopted path, the reuse decision and the
			// supersede link all survive.
			var attempts int
			if err := q.store.db.QueryRow(`SELECT COUNT(*) FROM attempts WHERE job_id=?`, upgrade.ID).Scan(&attempts); err != nil {
				t.Fatal(err)
			}
			if attempts != 1 {
				t.Fatalf("rejected repair created an Attempt: %d", attempts)
			}
			got := q.GetJob(upgrade.ID)
			if got.FileName != "SNOS-411-C.mp4" || got.Reuse != reuse || !got.IsUpgrade {
				t.Fatalf("rejected repair detached the Upgrade: %+v", got)
			}
			assertClaimOwner(t, q, output, upgrade.ID)
			assertClaimCount(t, q, upgrade.ID, 1)
			if old := q.GetJob(earlier.ID); old.SupersededBy != upgrade.ID {
				t.Fatalf("rejected repair disturbed the supersede link: %+v", old)
			}
		})
	}
}

// TestUpgradeMigrationFromVersionFivePreservesData proves the added columns do
// not disturb an existing database and that a second open is idempotent.
func TestUpgradeMigrationFromVersionFivePreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.db")
	q, err := Open(path, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	job := NewJob("old", "/missing/SNOS-411.mp4", "SNOS-411.mp4", "", "")
	if err := q.store.insertJob(job); err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"is_upgrade", "upgraded_from", "superseded_by", "earlier_signatures", "reuse"} {
		if _, err := q.store.db.Exec(`ALTER TABLE jobs DROP COLUMN ` + column); err != nil {
			t.Fatalf("drop %s: %v", column, err)
		}
	}
	if _, err := q.store.db.Exec(`PRAGMA user_version=5`); err != nil {
		t.Fatal(err)
	}
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}

	for round := 0; round < 2; round++ {
		reopened, err := Open(path, processorFunc(func(context.Context, *Job) error { return nil }), 1, 0)
		if err != nil {
			t.Fatalf("reopen %d: %v", round, err)
		}
		var version int
		if err := reopened.store.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil || version != 6 {
			t.Fatalf("round %d version = %d, %v", round, version, err)
		}
		got := reopened.GetJob("old")
		if got == nil || got.IsUpgrade || got.UpgradedFrom != nil || got.SupersededBy != "" || got.Reuse != "" {
			t.Fatalf("round %d migrated job = %+v", round, got)
		}
		if err := reopened.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
