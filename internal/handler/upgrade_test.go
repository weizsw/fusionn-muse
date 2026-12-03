package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fusionn-muse/internal/queue"
	"github.com/gin-gonic/gin"
)

// claimingProcessor claims one shared subtitle path, exactly as the real
// processor does, so a later Job with the same Video code takes it over.
type claimingProcessor struct{ output string }

func (p claimingProcessor) Process(ctx context.Context, job *queue.Job) error {
	return job.ClaimArtifacts(ctx, p.output)
}

func waitHandlerJob(t *testing.T, q *queue.Queue, id string, status queue.JobStatus) *queue.Job {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if job := q.GetJob(id); job != nil && job.Status == status {
			return job
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("job %s did not reach %s", id, status)
	return nil
}

func TestTaskDetailExposesUpgradeLinksAndRejectsSupersededActions(t *testing.T) {
	root := t.TempDir()
	output := filepath.Join(root, "subtitles", "SNOS-411.srt")
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(output, []byte("earlier subtitle"), 0644); err != nil {
		t.Fatal(err)
	}
	q := queue.New(claimingProcessor{output: output}, 1, 0)
	q.Start()
	defer q.Close()
	h := New(q, nil)
	router := gin.New()
	h.RegisterRoutes(router)

	for _, seed := range []struct{ id, name string }{{"earlier", "SNOS-411.mp4"}, {"later", "SNOS-411-C.mp4"}} {
		path := filepath.Join(root, seed.id+".mp4")
		if err := os.WriteFile(path, []byte("media-"+seed.id), 0644); err != nil {
			t.Fatal(err)
		}
		if err := q.Accept(queue.NewJob(seed.id, path, seed.name, "", "")); err != nil {
			t.Fatalf("accept %s: %v", seed.id, err)
		}
		waitHandlerJob(t, q, seed.id, queue.StatusCompleted)
	}

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/job/later", nil))
	var upgrade queue.TaskDetail
	if err := json.Unmarshal(response.Body.Bytes(), &upgrade); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || upgrade.Job == nil || !upgrade.Job.IsUpgrade ||
		len(upgrade.Job.UpgradedFrom) != 1 || upgrade.Job.UpgradedFrom[0] != "earlier" {
		t.Fatalf("upgrade detail=%d %s", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/v1/tasks/job/earlier", nil))
	var superseded queue.TaskDetail
	if err := json.Unmarshal(response.Body.Bytes(), &superseded); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || superseded.Job.SupersededBy != "later" || len(superseded.AllowedActions) != 0 {
		t.Fatalf("superseded detail=%d %s", response.Code, response.Body.String())
	}
	if strings.Contains(response.Body.String(), `"allowed_actions":["`) {
		t.Fatalf("superseded detail offered actions: %s", response.Body.String())
	}

	for _, action := range []string{`{"action":"retry"}`, `{"action":"resume"}`, `{"action":"retranslate"}`, `{"action":"retry","output_name":"renamed.mp4"}`} {
		response = httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/job/earlier/actions", strings.NewReader(action)))
		if response.Code != http.StatusConflict {
			t.Fatalf("%s on a Superseded Job = %d %s, want 409", action, response.Code, response.Body.String())
		}
	}

	response = httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/v1/tasks/actions", strings.NewReader(`{"action":"retry"}`)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("bulk action = %d %s, want 202", response.Code, response.Body.String())
	}
	var result queue.BulkTaskActionResult
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Accepted != 0 {
		t.Fatalf("bulk action accepted a Superseded Job: %s", response.Body.String())
	}
}
