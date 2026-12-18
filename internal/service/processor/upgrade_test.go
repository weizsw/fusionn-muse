package processor

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fusionn-muse/internal/client/apprise"
	"github.com/fusionn-muse/internal/config"
	"github.com/fusionn-muse/internal/mediaintake"
	"github.com/fusionn-muse/internal/queue"
)

// upgradeCalls counts the expensive work an Upgrade must not repeat.
type upgradeCalls struct {
	transcriptions atomic.Int32
	translations   atomic.Int32
}

func (c *upgradeCalls) reset() {
	c.transcriptions.Store(0)
	c.translations.Store(0)
}

// stubExecutors makes the first Job produce a normal result and records every
// later call, so a test can prove an Upgrade skipped that work.
func stubExecutors(t *testing.T, svc *Service, folders config.FoldersConfig, calls *upgradeCalls) {
	t.Helper()
	svc.resolveExecutors = func(config.Config) (transcriber, subtitleTranslator, error) {
		return transcriberFunc(func(context.Context, string) (string, error) {
				calls.transcriptions.Add(1)
				path := filepath.Join(folders.Process, "generated.srt")
				mustWriteTestFile(t, path, "earlier transcription")
				return path, nil
			}), subtitleTranslatorFunc(func(_ context.Context, input string) (string, error) {
				calls.translations.Add(1)
				path := filepath.Join(filepath.Dir(input), "generated.translation.srt")
				mustWriteTestFile(t, path, "earlier translated subtitle")
				return path, nil
			}), nil
	}
}

// blockingExecutors holds the Transcription lane open so a Job keeps an Active
// Attempt while a second submission is tried.
func blockingExecutors(svc *Service, release <-chan struct{}, started chan<- struct{}) {
	svc.resolveExecutors = func(config.Config) (transcriber, subtitleTranslator, error) {
		return transcriberFunc(func(context.Context, string) (string, error) {
				if started != nil {
					started <- struct{}{}
				}
				<-release
				return "", errors.New("released transcription")
			}), subtitleTranslatorFunc(func(_ context.Context, _ string) (string, error) {
				return "", errors.New("released translation")
			}), nil
	}
}

func openUpgradeQueue(t *testing.T, svc *Service, folders config.FoldersConfig) *queue.Queue {
	t.Helper()
	q, err := queue.Open(filepath.Join(filepath.Dir(folders.Process), "state.db"), svc, 1, 0)
	if err != nil {
		t.Fatalf("open queue: %v", err)
	}
	q.Start()
	t.Cleanup(func() { _ = q.Close() })
	return q
}

func newUpgradeJob(t *testing.T, id, root, fileName, content string) *queue.Job {
	t.Helper()
	source := filepath.Join(root, "input-"+id, fileName)
	mustWriteTestFile(t, source, content)
	return queue.NewJob(id, source, fileName, strings.TrimSuffix(fileName, filepath.Ext(fileName)), "")
}

// TestUpgradeReusesPublishedSubtitleAndReplacesEarlierMedia is the MIDA-882
// failure: a better version of a finished title must complete without
// Transcribing or Translating again, and its video must replace the old one.
func TestUpgradeReusesPublishedSubtitleAndReplacesEarlierMedia(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	oldSubtitle, err := os.ReadFile(filepath.Join(folders.Subtitles, "MIDA-882.srt"))
	if err != nil {
		t.Fatalf("read first published subtitle: %v", err)
	}
	if calls.transcriptions.Load() != 1 || calls.translations.Load() != 1 {
		t.Fatalf("first job calls = %d/%d, want 1/1", calls.transcriptions.Load(), calls.translations.Load())
	}

	calls.reset()
	root := filepath.Dir(folders.Process)
	second := newUpgradeJob(t, "second", root, "MIDA-882.mp4", "better version")
	if err := q.Accept(second); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, second.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 0 || calls.translations.Load() != 0 {
		t.Fatalf("upgrade repeated work: ASR=%d LLM=%d", calls.transcriptions.Load(), calls.translations.Load())
	}
	secondJob := q.GetJob(second.ID)
	if !secondJob.IsUpgrade {
		t.Fatalf("upgrade job = %+v, want IsUpgrade", secondJob)
	}
	if secondJob.Reuse != queue.ReuseTranslatedSubtitle {
		t.Fatalf("reuse = %q, want %q", secondJob.Reuse, queue.ReuseTranslatedSubtitle)
	}
	if secondJob.TranslatedPath != filepath.Join(folders.Subtitles, "MIDA-882.srt") {
		t.Fatalf("translated path = %q, want the reused published subtitle", secondJob.TranslatedPath)
	}
	if !containsString(secondJob.UpgradedFrom, first.ID) {
		t.Fatalf("upgraded_from = %v, want %s", secondJob.UpgradedFrom, first.ID)
	}
	if superseded := q.GetJob(first.ID); superseded.SupersededBy != second.ID {
		t.Fatalf("first job superseded_by = %q, want %q", superseded.SupersededBy, second.ID)
	}
	if got, err := os.ReadFile(filepath.Join(folders.Subtitles, "MIDA-882.srt")); err != nil || string(got) != string(oldSubtitle) {
		t.Fatalf("delivered subtitle = %q, %v; want the earlier translation", got, err)
	}
	scrapingSub := filepath.Join(folders.Scraping, "MIDA-882.srt")
	if got, err := os.ReadFile(scrapingSub); err != nil || string(got) != string(oldSubtitle) {
		t.Fatalf("scraping subtitle = %q, %v; want the reused translation", got, err)
	}
	if sameFile(t, filepath.Join(folders.Subtitles, "MIDA-882.srt"), scrapingSub) {
		t.Fatal("scraping subtitle is hard-linked to subtitles backup; want independent copy")
	}
	delivered, err := os.ReadFile(filepath.Join(folders.Scraping, "MIDA-882.mp4"))
	if err != nil || string(delivered) != "better version" {
		t.Fatalf("scraping media = %q, %v; want the upgrade's media", delivered, err)
	}
	if err := secondJob.ValidateMedia(filepath.Join(folders.Scraping, "MIDA-882.mp4")); err != nil {
		t.Fatalf("delivered media is not the upgrade's own: %v", err)
	}
}

// TestUpgradeAdoptsOrphanPublishedSubtitle is the SNOS-321 failure: a subtitle
// that predates the state database must make the Job complete without ASR.
func TestUpgradeAdoptsOrphanPublishedSubtitle(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "SNOS-321.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	orphan := filepath.Join(folders.Subtitles, "SNOS-321.srt")
	mustWriteTestFile(t, orphan, "pre-SQLite subtitle")

	job := newUpgradeJob(t, "orphan", filepath.Dir(folders.Process), "SNOS-321.mp4", "media")
	if err := q.Accept(job); err != nil {
		t.Fatalf("accept orphan upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, job.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 0 || calls.translations.Load() != 0 {
		t.Fatalf("orphan reuse repeated work: ASR=%d LLM=%d", calls.transcriptions.Load(), calls.translations.Load())
	}
	got := q.GetJob(job.ID)
	if !got.IsUpgrade || got.Reuse != queue.ReuseTranslatedSubtitle {
		t.Fatalf("job = %+v, want an Upgrade reusing the orphan subtitle", got)
	}
	if data, err := os.ReadFile(orphan); err != nil || string(data) != "pre-SQLite subtitle" {
		t.Fatalf("orphan subtitle = %q, %v; want it kept in place", data, err)
	}
	scrapingSub := filepath.Join(folders.Scraping, "SNOS-321.srt")
	if data, err := os.ReadFile(scrapingSub); err != nil || string(data) != "pre-SQLite subtitle" {
		t.Fatalf("scraping subtitle = %q, %v; want orphan subtitle copied alongside video", data, err)
	}
	if sameFile(t, orphan, scrapingSub) {
		t.Fatal("scraping subtitle is hard-linked to subtitles backup; want independent copy")
	}
	if !fileExists(filepath.Join(folders.Scraping, "SNOS-321.mp4")) {
		t.Fatal("orphan upgrade was not delivered")
	}
}

// TestUpgradeReusesTranscriptionTranslatesIt covers the second reuse rule: the
// earlier version stopped after Transcription, so only Translation runs.
func TestUpgradeReusesTranscriptionTranslatesIt(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "JUQ-250.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	// The first Job fails at Translation, leaving its Transcription behind.
	svc.resolveExecutors = func(config.Config) (transcriber, subtitleTranslator, error) {
		return transcriberFunc(func(context.Context, string) (string, error) {
				path := filepath.Join(folders.Process, "generated.srt")
				mustWriteTestFile(t, path, "persisted transcription")
				return path, nil
			}), subtitleTranslatorFunc(func(context.Context, string) (string, error) {
				return "", errors.New("LLM unavailable")
			}), nil
	}
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusFailed)
	if !fileExists(filepath.Join(folders.Transcriptions, "JUQ-250.srt")) {
		t.Fatal("first job left no transcription")
	}

	calls.reset()
	stubExecutors(t, svc, folders, &calls)
	upgrade := newUpgradeJob(t, "upgrade", filepath.Dir(folders.Process), "JUQ-250.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 0 {
		t.Fatalf("upgrade repeated Transcription: %d calls", calls.transcriptions.Load())
	}
	if calls.translations.Load() != 1 {
		t.Fatalf("upgrade translations = %d, want the reused Transcription translated once", calls.translations.Load())
	}
	got := q.GetJob(upgrade.ID)
	if got.Reuse != queue.ReuseTranscription {
		t.Fatalf("reuse = %q, want %q", got.Reuse, queue.ReuseTranscription)
	}
	if got.SubtitlePath != filepath.Join(folders.Transcriptions, "JUQ-250.srt") {
		t.Fatalf("subtitle path = %q, want the reused Transcription", got.SubtitlePath)
	}
	if data, err := os.ReadFile(filepath.Join(folders.Subtitles, "JUQ-250.srt")); err != nil || string(data) != "earlier translated subtitle" {
		t.Fatalf("delivered subtitle = %q, %v", data, err)
	}
}

// TestUpgradeWithoutEarlierSubtitleProcessesFully covers the third reuse rule.
func TestUpgradeWithoutEarlierSubtitleProcessesFully(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "SSNI-083.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	// A light first Job owns only the media paths: no subtitle, no Transcription.
	first.IsLight = true
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept light first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	calls.reset()
	upgrade := newUpgradeJob(t, "full", filepath.Dir(folders.Process), "SSNI-083.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 1 || calls.translations.Load() != 1 {
		t.Fatalf("full upgrade calls = %d/%d, want 1/1", calls.transcriptions.Load(), calls.translations.Load())
	}
	if got := q.GetJob(upgrade.ID); got.Reuse == queue.ReuseTranslatedSubtitle || got.Reuse == queue.ReuseTranscription {
		t.Fatalf("reuse = %q, want no reuse", got.Reuse)
	}
}

// TestUpgradeKeepsEarlierSubtitleAsSecondTrack checks the light path: a new
// media with Sufficient Chinese subtitle coverage is delivered as before, while
// the earlier translated subtitle stays on disk.
func TestUpgradeKeepsEarlierSubtitleAsSecondTrack(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "SSNI-083.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	earlier := filepath.Join(folders.Subtitles, "SSNI-083.srt")

	calls.reset()
	// Chinese sidecar suffix makes the new media light.
	light := newUpgradeJob(t, "light", filepath.Dir(folders.Process), "SSNI-083-C.mp4", "better version")
	if err := q.Accept(light); err != nil {
		t.Fatalf("accept light upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, light.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 0 || calls.translations.Load() != 0 {
		t.Fatalf("light upgrade ran heavy work: ASR=%d LLM=%d", calls.transcriptions.Load(), calls.translations.Load())
	}
	if data, err := os.ReadFile(earlier); err != nil || string(data) != "earlier translated subtitle" {
		t.Fatalf("earlier translated subtitle = %q, %v; want it kept as a second track", data, err)
	}
	if !fileExists(filepath.Join(folders.Scraping, "SSNI-083.mp4")) {
		t.Fatal("light upgrade was not delivered")
	}
}

// TestUpgradeRemovesEarlierMediaAtEveryLocation proves the earlier version's
// media survives until delivery and is gone afterwards, at every known location.
func TestUpgradeRemovesEarlierMediaAtEveryLocation(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	earlier := q.GetJob(first.ID)
	signature := queue.FileSignature(filepath.Join(folders.Scraping, "MIDA-882.mp4"))
	if signature == "" || signature != earlier.ContentSignature {
		t.Fatalf("scraping media signature = %q, want the Job's %q", signature, earlier.ContentSignature)
	}

	// A failed earlier Job also leaves the same media inside processing.
	leftover := filepath.Join(folders.Process, "MIDA-882.mp4")
	if err := os.MkdirAll(filepath.Dir(leftover), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(folders.Scraping, "MIDA-882.mp4"), leftover); err != nil {
		t.Fatalf("place an earlier version inside processing: %v", err)
	}

	upgrade := newUpgradeJob(t, "cleanup", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	if fileExists(leftover) {
		t.Fatalf("earlier media still at %s, want it removed at delivery", leftover)
	}
	if data, err := os.ReadFile(filepath.Join(folders.Scraping, "MIDA-882.mp4")); err != nil || string(data) != "better version" {
		t.Fatalf("delivered media = %q, %v; want the upgrade's media", data, err)
	}
	if got := q.GetJob(upgrade.ID); got.IsUpgrade {
		// The takeover only adopted an unowned leftover, so nothing was superseded.
		if len(got.UpgradedFrom) != 1 || got.UpgradedFrom[0] != first.ID {
			t.Fatalf("upgraded_from = %v, want [%s]", got.UpgradedFrom, first.ID)
		}
	}
}

// TestUpgradeRefusesMismatchedEarlierMedia proves a file that is not the earlier
// version is never deleted: the Job fails with an artifact conflict instead.
func TestUpgradeRefusesMismatchedEarlierMedia(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	stray := filepath.Join(folders.Failed, "MIDA-882.mp4")
	mustWriteTestFile(t, stray, "somebody else's media")
	upgrade := newUpgradeJob(t, "mismatch", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusFailed)

	if got := q.GetJob(upgrade.ID); !strings.Contains(got.Error, "artifact conflict") {
		t.Fatalf("failure = %q, want an artifact conflict", got.Error)
	}
	if data, err := os.ReadFile(stray); err != nil || string(data) != "somebody else's media" {
		t.Fatalf("mismatched media = %q, %v; it must never be deleted", data, err)
	}
	if !fileExists(filepath.Join(folders.Scraping, "MIDA-882.mp4")) {
		t.Fatal("earlier media was removed before the Job failed")
	}
}

// TestUpgradeNeverDeletesUnownedHistoricalMedia covers media at a known location
// with no owning Job: it is taken over as an earlier result but never deleted.
func TestUpgradeNeverDeletesUnownedHistoricalMedia(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	orphan := filepath.Join(folders.Failed, "MIDA-882.mp4")
	mustWriteTestFile(t, orphan, "historical media with no Job")
	upgrade := newUpgradeJob(t, "unowned", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusFailed)

	if data, err := os.ReadFile(orphan); err != nil || string(data) != "historical media with no Job" {
		t.Fatalf("unowned historical media = %q, %v; it must never be deleted", data, err)
	}
}

// TestUpgradeRejectedWhileEarlierJobHasActiveAttempt keeps the no-cancellation-race rule.
func TestUpgradeRejectedWhileEarlierJobHasActiveAttempt(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	blockingExecutors(svc, release, started)
	q := openUpgradeQueue(t, svc, folders)

	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first job never started Transcribing")
	}

	blocked := newUpgradeJob(t, "blocked", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(blocked); err != nil {
		close(release)
		t.Fatalf("accept blocked upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, blocked.ID, queue.StatusFailed)
	got := q.GetJob(blocked.ID)
	if !strings.Contains(got.Error, "artifact conflict") {
		close(release)
		t.Fatalf("failure while the earlier Job is active = %q, want an artifact conflict", got.Error)
	}
	if got.IsUpgrade || got.SupersededBy != "" {
		close(release)
		t.Fatalf("blocked job took over anyway: %+v", got)
	}
	if owner := q.GetJob(first.ID); owner.SupersededBy != "" {
		close(release)
		t.Fatalf("active earlier Job was superseded: %q", owner.SupersededBy)
	}
	close(release)
	waitRecoveryStatus(t, q, first.ID, queue.StatusFailed)
}

// TestUpgradeRejectedWithoutVideoCode keeps unrelated same-name media apart.
func TestUpgradeRejectedWithoutVideoCode(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "movie.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	other := newUpgradeJob(t, "other", filepath.Dir(folders.Process), "movie.mp4", "unrelated media")
	if err := q.Accept(other); err != nil {
		t.Fatalf("accept same-name media: %v", err)
	}
	waitRecoveryStatus(t, q, other.ID, queue.StatusFailed)
	if got := q.GetJob(other.ID); !strings.Contains(got.Error, "artifact conflict") {
		t.Fatalf("failure = %q, want an artifact conflict without a Video code", got.Error)
	}
	if got := q.GetJob(other.ID); got.IsUpgrade {
		t.Fatalf("same-name media became an Upgrade without a Video code: %+v", got)
	}
	if data, err := os.ReadFile(filepath.Join(folders.Scraping, "movie.mp4")); err != nil || string(data) != "video" {
		t.Fatalf("earlier media = %q, %v; it must be unchanged", data, err)
	}
}

// TestUpgradeReuseSurvivesRestartAndResume proves the reuse decision is durable:
// after the Job is interrupted, Resume finishes without any ASR or LLM call.
func TestUpgradeReuseSurvivesRestartAndResume(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	dbPath := filepath.Join(filepath.Dir(folders.Process), "state.db")
	q, err := queue.Open(dbPath, svc, 1, 0)
	if err != nil {
		t.Fatalf("open queue: %v", err)
	}
	q.Start()
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()
	// Abort the delivered checkpoint, so the service stops as if it crashed
	// after the media was moved but before the Job recorded completion.
	if _, err := db.Exec(`CREATE TRIGGER reject_delivered_checkpoint BEFORE UPDATE ON attempts
		WHEN NEW.current_stage='delivered' BEGIN SELECT RAISE(ABORT,'storage unavailable at delivery'); END`); err != nil {
		t.Fatalf("install trigger: %v", err)
	}

	calls.reset()
	upgrade := newUpgradeJob(t, "restart", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := q.GetJob(upgrade.ID); got != nil && got.Checkpoint == queue.StageDelivered {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	_ = q.Close()
	if _, err := db.Exec(`DROP TRIGGER reject_delivered_checkpoint`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}

	q, err = queue.Open(dbPath, svc, 1, 0)
	if err != nil {
		t.Fatalf("reopen queue: %v", err)
	}
	defer q.Close()
	q.Start()
	interrupted := q.GetJob(upgrade.ID)
	if interrupted.Status != queue.StatusInterrupted {
		t.Fatalf("job after restart = %+v, want interrupted", interrupted)
	}
	if interrupted.Reuse != queue.ReuseTranslatedSubtitle {
		t.Fatalf("reuse after restart = %q, want the recorded decision", interrupted.Reuse)
	}
	if err := q.Resume(upgrade.ID); err != nil {
		t.Fatalf("resume: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)
	if calls.transcriptions.Load() != 0 || calls.translations.Load() != 0 {
		t.Fatalf("resume repeated work: ASR=%d LLM=%d", calls.transcriptions.Load(), calls.translations.Load())
	}
}

// TestUpgradeSecondTakeoverKeepsEveryEarlierVersion proves the decision survives a
// second takeover: reuse is re-decided, and the second earlier media is still
// removable by its own signature.
func TestUpgradeSecondTakeoverKeepsEveryEarlierVersion(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	// The first upgrade fails at delivery, leaving its own media in processing.
	svc.resolveExecutors = nil
	second := newUpgradeJob(t, "second", filepath.Dir(folders.Process), "MIDA-882.mp4", "second version")
	if err := q.Accept(second); err != nil {
		t.Fatalf("accept first upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, second.ID, queue.StatusCompleted)

	third := newUpgradeJob(t, "third", filepath.Dir(folders.Process), "MIDA-882.mp4", "third version")
	if err := q.Accept(third); err != nil {
		t.Fatalf("accept second upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, third.ID, queue.StatusCompleted)

	got := q.GetJob(third.ID)
	if !got.IsUpgrade || got.Reuse != queue.ReuseTranslatedSubtitle {
		t.Fatalf("second upgrade = %+v, want reuse re-decided after the takeover", got)
	}
	for _, earlier := range []string{first.ID, second.ID} {
		if !containsString(got.UpgradedFrom, earlier) {
			t.Fatalf("upgraded_from = %v, want %s kept", got.UpgradedFrom, earlier)
		}
		if superseded := q.GetJob(earlier); superseded.SupersededBy != third.ID {
			t.Fatalf("%s superseded_by = %q, want %q", earlier, superseded.SupersededBy, third.ID)
		}
	}
	if data, err := os.ReadFile(filepath.Join(folders.Scraping, "MIDA-882.mp4")); err != nil || string(data) != "third version" {
		t.Fatalf("delivered media = %q, %v; want the latest upgrade's media", data, err)
	}
}

// TestUpgradeKeepsEarlierMediaWhenReusedSubtitleVanishes is the verifier's
// ordering case: the Upgrade recorded that it reuses the earlier translated
// subtitle, and that subtitle is then missing at delivery. Delivery must fail
// without deleting the earlier version's media, because it never actually had a
// subtitle to hand over.
func TestUpgradeKeepsEarlierMediaWhenReusedSubtitleVanishes(t *testing.T) {
	svc, _, folders, earlier := newProcessFixture(t, "MIDA-882.mp4")
	// The earlier version's media still sits at its two canonical locations.
	earlierMedia := filepath.Join(folders.Scraping, "MIDA-882.mp4")
	mustWriteTestFile(t, earlierMedia, "earlier version")
	if err := os.MkdirAll(folders.Failed, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(earlierMedia, filepath.Join(folders.Failed, "MIDA-882.mp4")); err != nil {
		t.Fatalf("place the earlier version in failed: %v", err)
	}

	// The Upgrade already moved its own media into processing and decided to
	// reuse the earlier published subtitle, which is now gone.
	processingPath := filepath.Join(folders.Process, "MIDA-882.mp4")
	mustWriteTestFile(t, processingPath, "better version")
	upgradeSource := filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4")
	mustWriteTestFile(t, upgradeSource, "better version")
	upgrade := queue.NewJob("upgrade", upgradeSource, "MIDA-882.mp4", "MIDA-882", "")
	upgrade.IsUpgrade = true
	upgrade.Reuse = queue.ReuseTranslatedSubtitle
	upgrade.EarlierSignatures = []string{queue.FileSignature(earlierMedia)}
	upgrade.ContentSignature = queue.FileSignature(processingPath)
	upgrade.MediaID = upgrade.ContentSignature
	upgrade.ProcessingPath = processingPath
	upgrade.StartStage = queue.StageDelivering
	upgrade.AttemptKind = queue.AttemptManual

	if _, err := svc.ProcessStage(context.Background(), upgrade); err == nil {
		t.Fatal("delivery without the reused subtitle must fail")
	}
	for _, path := range []string{earlierMedia, filepath.Join(folders.Failed, "MIDA-882.mp4")} {
		if data, err := os.ReadFile(path); err != nil || string(data) != "earlier version" {
			t.Fatalf("earlier media at %s = %q, %v; a failed delivery must not delete it", path, data, err)
		}
	}
	if data, err := os.ReadFile(processingPath); err != nil || string(data) != "better version" {
		t.Fatalf("upgrade media = %q, %v; it must be kept for a retry", data, err)
	}
	if fileExists(filepath.Join(folders.Scraping, "MIDA-882.srt")) {
		t.Fatal("failed upgrade created a subtitle in scraping folder")
	}
	if earlier.IsUpgrade {
		t.Fatal("fixture job must not be an upgrade")
	}
}

// TestUpgradeSetAsideKeepsEveryDisplacedCopy proves two displaced earlier copies
// coexist in the holding area instead of colliding on one name, and that delivery
// then removes both. Without the per-source holding name, the second displacement
// would fail the Job.
func TestUpgradeSetAsideKeepsEveryDisplacedCopy(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	signature := queue.FileSignature(mustWriteEarlierMedia(t, folders.Scraping, "MIDA-882.mp4"))
	job := queue.NewJob("upgrade", filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true
	job.EarlierSignatures = []string{signature}

	staged := filepath.Join(folders.Staging, "MIDA-882.mp4")
	processed := filepath.Join(folders.Process, "MIDA-882.mp4")
	for _, path := range []string{staged, processed} {
		mustWriteEarlierMedia(t, filepath.Dir(path), filepath.Base(path))
	}
	for _, path := range []string{staged, processed} {
		if queue.FileSignature(path) != signature {
			t.Fatalf("fixture at %s does not carry the earlier signature", path)
		}
		if err := svc.setAsideEarlierMedia(context.Background(), job, path); err != nil {
			t.Fatalf("set aside %s: %v", path, err)
		}
	}
	root := filepath.Join(folders.Failed, ".upgrade-earlier", job.ID)
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 2 {
		t.Fatalf("holding area = %v, %v; want both displaced copies", entries, err)
	}
	for _, path := range []string{staged, processed} {
		if fileExists(path) {
			t.Fatalf("canonical path %s was not freed", path)
		}
	}
	for _, entry := range entries {
		if queue.FileSignature(filepath.Join(root, entry.Name())) != signature {
			t.Fatalf("held copy %s lost the earlier content", entry.Name())
		}
	}
	// Delivery removes both held copies and the holding folder.
	if err := svc.removeHeldEarlierMedia(job); err != nil {
		t.Fatalf("remove held earlier media: %v", err)
	}
	if fileExists(root) {
		t.Fatal("holding area survived delivery")
	}
}

// TestUpgradeSetAsideRetainsTwoDifferentEarlierVersions is the two-signature
// collision case: the holding folder already contains earlier version A, and
// canonical media still holds a different earlier version B. Displacing B must not
// delete it, and neither copy may leave the filesystem before delivery.
func TestUpgradeSetAsideRetainsTwoDifferentEarlierVersions(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	job := queue.NewJob("upgrade", filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true

	// B is the version still sitting at a canonical path.
	canonicalB := filepath.Join(folders.Process, "MIDA-882.mp4")
	if err := os.MkdirAll(folders.Process, 0755); err != nil {
		t.Fatal(err)
	}
	mustWriteTestFile(t, canonicalB, "second earlier version")
	signatureB := queue.FileSignature(canonicalB)

	// A is what a previous Attempt already displaced, in this Job's holding folder.
	// Its name is the slot a signature-less holding identity would pick for B too,
	// which is exactly the collision the verifier reported.
	root := filepath.Join(folders.Failed, ".upgrade-earlier", job.ID)
	heldA := filepath.Join(root, "process-MIDA-882.mp4")
	mustWriteTestFile(t, heldA, "first earlier version")
	signatureA := queue.FileSignature(heldA)
	if signatureA == signatureB {
		t.Fatal("fixture versions must differ")
	}
	job.EarlierSignatures = []string{signatureA, signatureB}

	if err := svc.setAsideEarlierMedia(context.Background(), job, canonicalB); err != nil {
		t.Fatalf("displace B while A waits: %v", err)
	}
	if data, err := os.ReadFile(heldA); err != nil || string(data) != "first earlier version" {
		t.Fatalf("held A = %q, %v; it must be untouched", data, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read holding folder: %v", err)
	}
	held := make(map[string]int, len(entries))
	for _, entry := range entries {
		held[queue.FileSignature(filepath.Join(root, entry.Name()))]++
	}
	// The old duplicate branch deleted B after only checking that the slot held SOME
	// earlier signature. Both versions must survive until delivery.
	if held[signatureA] != 1 || held[signatureB] != 1 {
		t.Fatalf("held signatures = %v, want exactly one copy of A and of B", held)
	}
	// Delivery then removes both, and nothing else is left.
	if err := svc.removeHeldEarlierMedia(job); err != nil {
		t.Fatalf("clean holding: %v", err)
	}
	if fileExists(root) {
		t.Fatal("holding folder survived cleanup")
	}
}

// TestUpgradeHoldingCleanupRejectsSymlink proves holding cleanup never follows or
// deletes a symlink planted in the Job's holding folder: it is an artifact
// conflict, and both the link and its target survive.
func TestUpgradeHoldingCleanupRejectsSymlink(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	job := queue.NewJob("upgrade", filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true

	target := filepath.Join(folders.Scraping, "MIDA-882.mp4")
	mustWriteTestFile(t, target, "earlier version")
	job.EarlierSignatures = []string{queue.FileSignature(target)}

	root := filepath.Join(folders.Failed, ".upgrade-earlier", job.ID)
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "held.srt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("plant held symlink: %v", err)
	}

	err := svc.removeHeldEarlierMedia(job)
	if !errors.Is(err, queue.ErrArtifactConflict) {
		t.Fatalf("holding cleanup = %v, want an artifact conflict for a symlink", err)
	}
	if info, statErr := os.Lstat(link); statErr != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("held symlink = %v, %v; it must remain", info, statErr)
	}
	if data, readErr := os.ReadFile(target); readErr != nil || string(data) != "earlier version" {
		t.Fatalf("symlink target = %q, %v; it must remain intact", data, readErr)
	}
}

// TestUpgradeReusesPublishedSidecarSubtitle proves a prior light Job's published
// `.ass` sidecar is reused: a light delivery records the sidecar under the Job's
// TranslatedPath, so a later heavy Upgrade inherits it and must not repeat ASR/LLM.
func TestUpgradeReusesPublishedSidecarSubtitle(t *testing.T) {
	root := t.TempDir()
	cfgMgr := newTestConfigManager(t, root, "")
	t.Cleanup(cfgMgr.Stop)
	folders := config.FoldersConfig{
		Staging:        filepath.Join(root, "staging"),
		Process:        filepath.Join(root, "processing"),
		Scraping:       filepath.Join(root, "scraping"),
		Subtitles:      filepath.Join(root, "subtitles"),
		Transcriptions: filepath.Join(root, "transcriptions"),
		Failed:         filepath.Join(root, "failed"),
	}
	svc := New(cfgMgr, nil, folders, nil)
	svc.detectHardSubtitle = func(context.Context, string) (bool, error) { return false, nil }
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	// The first Job is light: a Chinese sidecar is published with its own extension.
	sidecar := filepath.Join(root, "input", "MIDA-882.ass")
	mustWriteTestFile(t, sidecar, "Subtitle: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,中文字幕")
	first := newUpgradeJob(t, "sidecar-first", root, "MIDA-882.mp4", "earlier version")
	first.IsLight = true
	first.SubtitleDetectionReason = mediaintake.SubtitleDetectionSidecar
	first.SidecarSubtitlePath = sidecar
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept light first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	published := q.GetJob(first.ID).TranslatedPath
	if filepath.Ext(published) != ".ass" || !fileExists(published) {
		t.Fatalf("light delivery recorded %q, want a published .ass subtitle", published)
	}
	// Simulate downstream mdcng consuming the first job's scraping sidecar before the upgrade arrives.
	if err := os.Remove(filepath.Join(folders.Scraping, "MIDA-882.ass")); err != nil {
		t.Fatalf("remove first scraping sidecar: %v", err)
	}

	calls.reset()
	upgrade := newUpgradeJob(t, "sidecar-upgrade", root, "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 0 || calls.translations.Load() != 0 {
		t.Fatalf("upgrade repeated work despite a published .ass: ASR=%d LLM=%d", calls.transcriptions.Load(), calls.translations.Load())
	}
	got := q.GetJob(upgrade.ID)
	if got.Reuse != queue.ReuseTranslatedSubtitle || got.TranslatedPath != published {
		t.Fatalf("job = reuse %q, translated %q; want the inherited %q", got.Reuse, got.TranslatedPath, published)
	}
	if data, err := os.ReadFile(published); err != nil || !strings.Contains(string(data), "中文字幕") {
		t.Fatalf("published sidecar = %q, %v; it must be delivered unchanged", data, err)
	}
	scrapingSub := filepath.Join(folders.Scraping, "MIDA-882.ass")
	if data, err := os.ReadFile(scrapingSub); err != nil || !strings.Contains(string(data), "中文字幕") {
		t.Fatalf("scraping sidecar = %q, %v; want reused .ass copied alongside upgraded video", data, err)
	}
	if sameFile(t, published, scrapingSub) {
		t.Fatal("scraping sidecar is hard-linked to subtitles backup; want independent copy")
	}
}

// TestUpgradeSelectionUsesOnlyClaimedSubtitles proves the selection boundary is
// the Job's own claim set, not the contents of the subtitles folder: a subtitle
// that exists on disk but is not claimed is never selected, and several claimed
// tracks resolve deterministically (current suffix first, then sorted order).
func TestUpgradeSelectionUsesOnlyClaimedSubtitles(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	cfg := *svc.cfgMgr.Get()

	unclaimed := filepath.Join(folders.Subtitles, "MIDA-882.zh.srt")
	mustWriteTestFile(t, unclaimed, "unclaimed subtitle")
	job := queue.NewJob("upgrade", filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true

	if got := svc.earlierTranslatedSubtitle(job, cfg, nil); got != "" {
		t.Fatalf("selection with no claims = %q, want nothing even though %s exists", got, unclaimed)
	}

	// Several claimed tracks: the current suffix wins.
	svc.cfgMgr.Get().Subtitle.LanguageSuffix = "zh"
	cfg = *svc.cfgMgr.Get()
	current := filepath.Join(folders.Subtitles, "MIDA-882.zh.srt")
	other := filepath.Join(folders.Subtitles, "MIDA-882.en.srt")
	mustWriteTestFile(t, current, "current suffix")
	mustWriteTestFile(t, other, "other suffix")
	got := svc.earlierTranslatedSubtitle(job, cfg, []string{other, current})
	if got != current {
		t.Fatalf("selection = %q, want the current suffix %q", got, current)
	}

	// No current-suffix claim: the first claimed track in sorted order wins.
	got = svc.earlierTranslatedSubtitle(job, cfg, []string{other})
	if got != other {
		t.Fatalf("selection = %q, want the only claimed track %q", got, other)
	}

	// A claimed path outside the subtitles folder is never a subtitle.
	if got := svc.earlierTranslatedSubtitle(job, cfg, []string{filepath.Join(folders.Transcriptions, "MIDA-882.srt")}); got != "" {
		t.Fatalf("selection = %q, want nothing from a Transcription claim", got)
	}
}

// TestUpgradeSetAsideRejectsMismatchedHoldingSlot proves displacement never
// deletes when the holding slot contains different content: it is a conflict, and
// both files survive.
func TestUpgradeSetAsideRejectsMismatchedHoldingSlot(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	job := queue.NewJob("upgrade", filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true

	canonical := filepath.Join(folders.Process, "MIDA-882.mp4")
	if err := os.MkdirAll(folders.Process, 0755); err != nil {
		t.Fatal(err)
	}
	mustWriteTestFile(t, canonical, "earlier version A")
	signature := queue.FileSignature(canonical)
	job.EarlierSignatures = []string{signature, queue.FileSignature(mustWriteEarlierMedia(t, folders.Failed, "other.mp4"))}

	// Occupy the slot displacement will pick with DIFFERENT content.
	holding, err := svc.earlierMediaHoldingPath(job, canonical, signature)
	if err != nil {
		t.Fatalf("holding path: %v", err)
	}
	mustWriteTestFile(t, holding, "different earlier version B")

	err = svc.setAsideEarlierMedia(context.Background(), job, canonical)
	if !errors.Is(err, queue.ErrArtifactConflict) {
		t.Fatalf("displacement into an occupied slot = %v, want an artifact conflict", err)
	}
	for path, want := range map[string]string{canonical: "earlier version A", holding: "different earlier version B"} {
		if data, readErr := os.ReadFile(path); readErr != nil || string(data) != want {
			t.Fatalf("%s = %q, %v; both files must survive", path, data, readErr)
		}
	}
}

// TestUpgradeDisplacementResumesAfterCrash reproduces a crash between creating the
// held copy and removing the source: the same content sits in both places, and
// without recovery every Resume would fail forever.
func TestUpgradeDisplacementResumesAfterCrash(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "MIDA-882.mp4")
	job := queue.NewJob("upgrade", filepath.Join(filepath.Dir(folders.Process), "input", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true

	canonical := filepath.Join(folders.Process, "MIDA-882.mp4")
	if err := os.MkdirAll(folders.Process, 0755); err != nil {
		t.Fatal(err)
	}
	mustWriteTestFile(t, canonical, "earlier version")
	signature := queue.FileSignature(canonical)
	job.EarlierSignatures = []string{signature}

	holding, err := svc.earlierMediaHoldingPath(job, canonical, signature)
	if err != nil {
		t.Fatalf("holding path: %v", err)
	}
	mustWriteTestFile(t, holding, "earlier version")

	// The resumed Attempt must free the canonical path and keep the held copy.
	if err := svc.setAsideEarlierMedia(context.Background(), job, canonical); err != nil {
		t.Fatalf("resume displacement: %v", err)
	}
	if fileExists(canonical) {
		t.Fatal("canonical path was not freed, so the Resume cannot move its media in")
	}
	if data, readErr := os.ReadFile(holding); readErr != nil || string(data) != "earlier version" {
		t.Fatalf("held copy = %q, %v; it must survive until delivery", data, readErr)
	}
	if err := svc.removeHeldEarlierMedia(job); err != nil {
		t.Fatalf("clean holding: %v", err)
	}
}

func mustWriteEarlierMedia(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	mustWriteTestFile(t, path, "earlier version")
	return path
}

// TestUpgradeReplacesEarlierMediaHeldAtEveryLocation seeds signed earlier copies
// at all four canonical locations at once, which is the collision case: two
// displaced copies must coexist and be durably discoverable, and none may be
// deleted before delivery.
func TestUpgradeReplacesEarlierMediaHeldAtEveryLocation(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	earlierSignature := q.GetJob(first.ID).ContentSignature
	staged := filepath.Join(folders.Staging, "MIDA-882.mp4")
	processed := filepath.Join(folders.Process, "MIDA-882.mp4")
	// Scraping already holds the earlier version; also seed staging, processing
	// and failed with the same signed content.
	for _, path := range []string{staged, processed, filepath.Join(folders.Failed, "MIDA-882.mp4")} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(folders.Scraping, "MIDA-882.mp4"), path); err != nil {
			t.Fatalf("seed earlier media at %s: %v", path, err)
		}
	}
	for _, path := range []string{staged, processed, filepath.Join(folders.Failed, "MIDA-882.mp4"), filepath.Join(folders.Scraping, "MIDA-882.mp4")} {
		if queue.FileSignature(path) != earlierSignature {
			t.Fatalf("seed at %s does not carry the earlier signature", path)
		}
	}

	upgrade := newUpgradeJob(t, "all-locations", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	for _, path := range []string{staged, processed, filepath.Join(folders.Failed, "MIDA-882.mp4")} {
		if fileExists(path) {
			t.Fatalf("earlier media still at %s after delivery", path)
		}
	}
	if data, err := os.ReadFile(filepath.Join(folders.Scraping, "MIDA-882.mp4")); err != nil || string(data) != "better version" {
		t.Fatalf("delivered media = %q, %v; want the upgrade's media", data, err)
	}
	if remaining, err := os.ReadDir(filepath.Join(folders.Failed, ".upgrade-earlier")); err == nil && len(remaining) > 0 {
		t.Fatalf("earlier media holding area still has %d entries after delivery", len(remaining))
	}
}

// TestUpgradeCleansInheritedHoldingFromFailedIntermediate is the verifier's
// inheritance case: an intermediate Upgrade B displaces the earlier version into
// its own holding folder and then fails, C supersedes B and delivers. C must clear
// B's leftovers too, or the earlier media is stranded forever.
func TestUpgradeCleansInheritedHoldingFromFailedIntermediate(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	earlierSignature := q.GetJob(first.ID).ContentSignature

	// B takes over while the earlier version still blocks its staging path, then
	// fails before delivering, leaving the displaced copy behind.
	blocker := filepath.Join(folders.Staging, "MIDA-882.mp4")
	if err := os.MkdirAll(folders.Staging, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(folders.Scraping, "MIDA-882.mp4"), blocker); err != nil {
		t.Fatalf("place the earlier version in staging: %v", err)
	}
	intermediate := queue.NewJob("intermediate", filepath.Join(filepath.Dir(folders.Process), "intermediate", "MIDA-882.mp4"), "MIDA-882.mp4", "MIDA-882", "")
	mustWriteTestFile(t, intermediate.SourcePath, "intermediate version")
	intermediate.IsUpgrade = true
	intermediate.EarlierSignatures = []string{earlierSignature}
	if err := svc.setAsideEarlierMedia(context.Background(), intermediate, blocker); err != nil {
		t.Fatalf("intermediate displacement: %v", err)
	}
	intermediateHolding := filepath.Join(folders.Failed, ".upgrade-earlier", intermediate.ID)
	if entries, err := os.ReadDir(intermediateHolding); err != nil || len(entries) != 1 {
		t.Fatalf("intermediate holding = %v, %v; want the displaced earlier copy", entries, err)
	}

	// C supersedes B and delivers. B is recorded as an earlier Job of C.
	upgrade := newUpgradeJob(t, "inheriting", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	upgrade.IsUpgrade = true
	upgrade.UpgradedFrom = []string{first.ID, intermediate.ID}
	upgrade.EarlierSignatures = append([]string{earlierSignature}, upgrade.ContentSignature)
	if err := svc.removeHeldEarlierMedia(upgrade); err != nil {
		t.Fatalf("clean inherited holding: %v", err)
	}
	if fileExists(intermediateHolding) {
		t.Fatal("the failed intermediate Upgrade's holding folder survived the later takeover")
	}
	if fileExists(filepath.Join(folders.Failed, ".upgrade-earlier", first.ID)) {
		t.Fatal("the earlier Job's holding folder survived the later takeover")
	}
}

// TestUpgradeReuseSelectionUsesEarlierSuffix is #42: the earlier version published
// MIDA-882.zh-CN.srt, the operator changed the suffix to en BEFORE submitting the
// better version. Selection must find the earlier published subtitle rather than
// translate again.
func TestUpgradeReuseSelectionUsesEarlierSuffix(t *testing.T) {
	root := t.TempDir()
	cfgMgr := newTestConfigManager(t, root, "zh-CN")
	t.Cleanup(cfgMgr.Stop)
	folders := config.FoldersConfig{
		Staging:        filepath.Join(root, "staging"),
		Process:        filepath.Join(root, "processing"),
		Scraping:       filepath.Join(root, "scraping"),
		Subtitles:      filepath.Join(root, "subtitles"),
		Transcriptions: filepath.Join(root, "transcriptions"),
		Failed:         filepath.Join(root, "failed"),
	}
	svc := New(cfgMgr, nil, folders, nil)
	svc.detectHardSubtitle = func(context.Context, string) (bool, error) { return false, nil }
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	first := newUpgradeJob(t, "before", root, "MIDA-882.mp4", "earlier version")
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	earlierSubtitle := filepath.Join(folders.Subtitles, "MIDA-882.zh-CN.srt")
	if !fileExists(earlierSubtitle) {
		t.Fatalf("first job published no %s", earlierSubtitle)
	}

	// The operator changes the suffix BEFORE the new submission.
	cfgMgr.Get().Subtitle.LanguageSuffix = "en"
	calls.reset()
	upgrade := newUpgradeJob(t, "after", root, "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	if calls.transcriptions.Load() != 0 || calls.translations.Load() != 0 {
		t.Fatalf("upgrade repeated work after a suffix change: ASR=%d LLM=%d", calls.transcriptions.Load(), calls.translations.Load())
	}
	got := q.GetJob(upgrade.ID)
	if got.Reuse != queue.ReuseTranslatedSubtitle || got.TranslatedPath != earlierSubtitle {
		t.Fatalf("job = reuse %q, translated %q; want the earlier published %q", got.Reuse, got.TranslatedPath, earlierSubtitle)
	}
}

// TestUpgradeReuseAdoptionIsDurableImmediately is #35: the kind AND the adopted
// path must be committed together, before any stage write. A crash right after the
// adoption must not leave a recorded kind pointing at a path that was never stored.
func TestUpgradeReuseAdoptionIsDurableImmediately(t *testing.T) {
	root := t.TempDir()
	cfgMgr := newTestConfigManager(t, root, "zh-CN")
	t.Cleanup(cfgMgr.Stop)
	folders := config.FoldersConfig{
		Staging:        filepath.Join(root, "staging"),
		Process:        filepath.Join(root, "processing"),
		Scraping:       filepath.Join(root, "scraping"),
		Subtitles:      filepath.Join(root, "subtitles"),
		Transcriptions: filepath.Join(root, "transcriptions"),
		Failed:         filepath.Join(root, "failed"),
	}
	dbPath := filepath.Join(root, "state.db")
	svc := New(cfgMgr, nil, folders, nil)
	svc.detectHardSubtitle = func(context.Context, string) (bool, error) { return false, nil }

	adopted := filepath.Join(folders.Subtitles, "MIDA-882.zh-CN.srt")
	mustWriteTestFile(t, adopted, "earlier translated subtitle")
	source := filepath.Join(root, "input", "MIDA-882.mp4")
	mustWriteTestFile(t, source, "better version")

	q, err := queue.Open(dbPath, svc, 1, 0)
	if err != nil {
		t.Fatalf("open queue: %v", err)
	}
	defer q.Close()
	q.Start()
	job := queue.NewJob("upgrade", source, "MIDA-882.mp4", "MIDA-882", "")
	job.IsUpgrade = true
	if err := q.Accept(job); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}

	// Catch every durable observation of the Job while it runs, so the first row that
	// carries the kind is checked for the path in that SAME row. A kind written
	// before the path would be observable as "reuse set, path empty".
	sampled := make(chan [2]string, 512)
	done := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-done:
				return
			default:
			}
			if got := q.GetJob(job.ID); got != nil && got.Reuse != "" {
				select {
				case sampled <- [2]string{got.Reuse, got.TranslatedPath}:
				default:
				}
				return
			}
		}
	}()
	waitRecoveryStatus(t, q, job.ID, queue.StatusCompleted)
	close(done)

	var first [2]string
	observed := false
	for sample := range sampled {
		first, observed = sample, true
		break
	}
	if !observed {
		t.Fatal("no durable observation carried the adoption")
	}
	if first[0] != queue.ReuseTranslatedSubtitle {
		t.Fatalf("first durable reuse = %q, want %q", first[0], queue.ReuseTranslatedSubtitle)
	}
	if first[1] != adopted {
		t.Fatalf("first durable row with reuse=%q had translated_path %q, want the adopted %q; kind and path must be committed together", first[0], first[1], adopted)
	}
	// It also survives a restart, since it is in the Job row and not in memory.
	if got := q.GetJob(job.ID); got.TranslatedPath != adopted || got.Reuse != queue.ReuseTranslatedSubtitle {
		t.Fatalf("after completion = reuse %q, translated %q; want the adopted values", got.Reuse, got.TranslatedPath)
	}
}

// TestUpgradeKeepsAdoptedSubtitleWhenLanguageSuffixChanges is #27: the Job adopted
// subtitles/MIDA-882.zh-CN.srt, then failed, then the operator changed
// language_suffix and retried with current settings. Delivery must keep using the
// adopted file instead of re-deriving a name that was never adopted.
func TestUpgradeKeepsAdoptedSubtitleWhenLanguageSuffixChanges(t *testing.T) {
	root := t.TempDir()
	cfgMgr := newTestConfigManager(t, root, "zh-CN")
	t.Cleanup(cfgMgr.Stop)
	folders := config.FoldersConfig{
		Staging:        filepath.Join(root, "staging"),
		Process:        filepath.Join(root, "processing"),
		Scraping:       filepath.Join(root, "scraping"),
		Subtitles:      filepath.Join(root, "subtitles"),
		Transcriptions: filepath.Join(root, "transcriptions"),
		Failed:         filepath.Join(root, "failed"),
	}
	svc := New(cfgMgr, nil, folders, nil)
	svc.detectHardSubtitle = func(context.Context, string) (bool, error) { return false, nil }
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)

	first := newUpgradeJob(t, "suffix-first", root, "MIDA-882.mp4", "earlier version")
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)
	adopted := filepath.Join(folders.Subtitles, "MIDA-882.zh-CN.srt")
	if data, err := os.ReadFile(adopted); err != nil || string(data) != "earlier translated subtitle" {
		t.Fatalf("adopted subtitle = %q, %v", data, err)
	}

	upgrade := newUpgradeJob(t, "suffix-upgrade", root, "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)
	if got := q.GetJob(upgrade.ID); got.TranslatedPath != adopted {
		t.Fatalf("translated path = %q, want the adopted %q", got.TranslatedPath, adopted)
	}

	// The operator changes the suffix and the Job runs again under new settings.
	cfgMgr.Get().Subtitle.LanguageSuffix = "en"
	if err := q.Retranslate(upgrade.ID); err == nil {
		t.Fatal("retranslation should not silently re-point an adopted subtitle")
	}
	// A retried delivery with current settings still finds the adopted file.
	if err := os.Remove(filepath.Join(folders.Scraping, "MIDA-882.zh-CN.srt")); err != nil {
		t.Fatalf("remove earlier scraping subtitle: %v", err)
	}
	delivery := *q.GetJob(upgrade.ID)
	delivery.StartStage = queue.StageDelivering
	delivery.AttemptKind = queue.AttemptManual
	if _, err := svc.ProcessStage(context.Background(), &delivery); err != nil {
		t.Fatalf("delivery with changed settings: %v", err)
	}
	if data, err := os.ReadFile(adopted); err != nil || string(data) != "earlier translated subtitle" {
		t.Fatalf("adopted subtitle = %q, %v; it must still be the delivered subtitle", data, err)
	}
	if fileExists(filepath.Join(folders.Subtitles, "MIDA-882.en.srt")) {
		t.Fatal("delivery invented a subtitle at the new suffix")
	}
	scrapingSub := filepath.Join(folders.Scraping, "MIDA-882.zh-CN.srt")
	if data, err := os.ReadFile(scrapingSub); err != nil || string(data) != "earlier translated subtitle" {
		t.Fatalf("scraping subtitle = %q, %v; want adopted subtitle copied to scraping", data, err)
	}
	if fileExists(filepath.Join(folders.Scraping, "MIDA-882.en.srt")) {
		t.Fatal("delivery invented a scraping subtitle at the new suffix")
	}
}

// TestUpgradeTranscriptionReuseRecordsTranscribedCheckpoint proves a reused
// Transcription passes through the Transcription stage once, in the Transcription
// lane, so the durable checkpoint exists before Translation starts. The translator
// observes that checkpoint itself, which is what makes the assertion non-vacuous:
// with the adoption step removed the checkpoint never reaches the database.
func TestUpgradeTranscriptionReuseRecordsTranscribedCheckpoint(t *testing.T) {
	svc, _, folders, _ := newProcessFixture(t, "JUQ-250.mp4")
	q := openUpgradeQueue(t, svc, folders)

	// Only a Transcription exists, so the Upgrade reuses it and translates.
	mustWriteTestFile(t, filepath.Join(folders.Transcriptions, "JUQ-250.srt"), "earlier transcription")
	var observedCheckpoint string
	var observations int
	svc.resolveExecutors = func(config.Config) (transcriber, subtitleTranslator, error) {
		return transcriberFunc(func(context.Context, string) (string, error) {
				t.Error("reused Transcription must not be transcribed again")
				return "", errors.New("unexpected ASR")
			}), subtitleTranslatorFunc(func(_ context.Context, input string) (string, error) {
				// Read the persisted Job while Translation runs: the transcribed
				// checkpoint must already be durable at this point.
				if got := q.GetJob("transcribed"); got != nil {
					observedCheckpoint = string(got.Checkpoint)
					observations++
				}
				path := filepath.Join(filepath.Dir(input), "reused.translation.srt")
				mustWriteTestFile(t, path, "translated from the reused transcription")
				return path, nil
			}), nil
	}

	upgrade := newUpgradeJob(t, "transcribed", filepath.Dir(folders.Process), "JUQ-250.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusCompleted)

	if observations == 0 {
		t.Fatal("Translation never ran, so the checkpoint order was not observed")
	}
	if observedCheckpoint != string(queue.StageTranscribed) {
		t.Fatalf("checkpoint while translating = %q, want %q recorded before Translation", observedCheckpoint, queue.StageTranscribed)
	}
	got := q.GetJob(upgrade.ID)
	if got.Reuse != queue.ReuseTranscription || got.Checkpoint != queue.StageDelivered {
		t.Fatalf("job = %+v, want a delivered reuse=transcription Job", got)
	}
	if data, err := os.ReadFile(got.TranslatedPath); err != nil || string(data) != "translated from the reused transcription" {
		t.Fatalf("delivered subtitle = %q, %v", data, err)
	}
}

// TestUpgradeRejectsSymlinkedEarlierMedia proves a symlink is never accepted as
// earlier media: the Job conflicts and the link stays.
func TestUpgradeRejectsSymlinkedEarlierMedia(t *testing.T) {
	svc, _, folders, first := newProcessFixture(t, "MIDA-882.mp4")
	var calls upgradeCalls
	stubExecutors(t, svc, folders, &calls)
	q := openUpgradeQueue(t, svc, folders)
	if err := q.Accept(first); err != nil {
		t.Fatalf("accept first job: %v", err)
	}
	waitRecoveryStatus(t, q, first.ID, queue.StatusCompleted)

	link := filepath.Join(folders.Failed, "MIDA-882.mp4")
	if err := os.MkdirAll(folders.Failed, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(folders.Scraping, "MIDA-882.mp4"), link); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	upgrade := newUpgradeJob(t, "symlink", filepath.Dir(folders.Process), "MIDA-882.mp4", "better version")
	if err := q.Accept(upgrade); err != nil {
		t.Fatalf("accept upgrade: %v", err)
	}
	waitRecoveryStatus(t, q, upgrade.ID, queue.StatusFailed)
	if got := q.GetJob(upgrade.ID); !strings.Contains(got.Error, "artifact conflict") {
		t.Fatalf("failure = %q, want an artifact conflict for symlinked media", got.Error)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlink at %s = %v, %v; it must remain a symlink", link, info, err)
	}
}

func TestUpgradeNotificationStatesReuse(t *testing.T) {
	type notification struct{ title, body string }
	sent := make(chan notification, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request apprise.NotifyRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode notification: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sent <- notification{title: request.Title, body: request.Body}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	svc := Service{apprise: apprise.NewClient(config.AppriseConfig{Enabled: true, BaseURL: server.URL, Key: "test"})}

	upgrade := queue.NewJob("upgrade", "/tmp/MIDA-882.mp4", "MIDA-882.mp4", "", "")
	upgrade.IsUpgrade = true
	upgrade.Reuse = queue.ReuseTranslatedSubtitle
	svc.notifySuccess(context.Background(), upgrade, map[string]time.Duration{})
	got := <-sent
	if !strings.Contains(got.title, "Upgrade") {
		t.Fatalf("title = %q, want it to mark an Upgrade", got.title)
	}
	if !strings.Contains(got.body, "reused the earlier translated subtitle") {
		t.Fatalf("body = %q, want the reused subtitle stated", got.body)
	}

	normal := queue.NewJob("normal", "/tmp/MIDA-883.mp4", "MIDA-883.mp4", "", "")
	svc.notifySuccess(context.Background(), normal, map[string]time.Duration{})
	got = <-sent
	if strings.Contains(got.title, "Upgrade") {
		t.Fatalf("title = %q, want a plain success for a normal Job", got.title)
	}
	if strings.Contains(got.body, "Upgrade:") {
		t.Fatalf("body = %q, want no Upgrade line for a normal Job", got.body)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
