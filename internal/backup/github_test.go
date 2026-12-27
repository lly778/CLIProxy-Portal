package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type fakeGitHub struct {
	private     bool
	corrupt     bool
	denyUpload  bool
	created     int
	deleted     []string
	rows        []release
	archive     []byte
	active      release
	title       string
	server      *httptest.Server
	onUpload    func()
	onDraftRead func(*release)
}

func fakeClient(t *testing.T) (*fakeGitHub, *GitHub) {
	t.Helper()
	f := &fakeGitHub{private: true}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-only-secret-token" {
			t.Error("missing token")
		}
		p := r.URL.Path
		switch {
		case p == "/repos/owner/private":
			_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "owner/private", "private": f.private})
		case p == "/repos/owner/private/releases" && r.Method == http.MethodPost:
			var payload struct {
				Name  string `json:"name"`
				Tag   string `json:"tag_name"`
				Body  string `json:"body"`
				Draft bool   `json:"draft"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			if !payload.Draft {
				t.Error("backup must upload as a draft first")
			}
			f.created++
			f.title = payload.Name
			f.active = release{ID: 999, Tag: payload.Tag, Body: payload.Body, Draft: true, URL: "https://github.com/owner/private/releases/tag/" + payload.Tag}
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(f.active)
		case p == "/repos/owner/private/releases/999/assets" && r.Method == http.MethodPost:
			if f.onUpload != nil {
				f.onUpload()
			}
			if f.denyUpload {
				http.Error(w, "private-secret-error-details", 403)
				return
			}
			body, _ := io.ReadAll(r.Body)
			name := r.URL.Query().Get("name")
			if name == archiveName {
				f.archive = body
			}
			a := asset{ID: 111, Name: name, State: "uploaded", Size: int64(len(body))}
			f.active.Assets = append(f.active.Assets, a)
			w.WriteHeader(201)
			_ = json.NewEncoder(w).Encode(a)
		case p == "/repos/owner/private/releases/assets/111":
			if r.Header.Get("Accept") != "application/octet-stream" {
				t.Error("download must request binary content")
			}
			if f.corrupt {
				_, _ = w.Write([]byte("corrupted"))
			} else {
				_, _ = w.Write(f.archive)
			}
		case p == "/repos/owner/private/releases/999" && r.Method == http.MethodPatch:
			f.active.Draft = false
			f.rows = append(f.rows, f.active)
			_ = json.NewEncoder(w).Encode(f.active)
		case p == "/repos/owner/private/releases/999" && r.Method == http.MethodGet:
			draft := f.active
			draft.Assets = append([]asset(nil), draft.Assets...)
			if f.onDraftRead != nil {
				f.onDraftRead(&draft)
			}
			_ = json.NewEncoder(w).Encode(draft)
		case p == "/repos/owner/private/releases" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(f.rows)
		case r.Method == http.MethodDelete:
			f.deleted = append(f.deleted, p)
			w.WriteHeader(204)
		default:
			http.Error(w, "not found", 404)
		}
	}))
	t.Cleanup(f.server.Close)
	g := NewGitHub("test-only-secret-token")
	g.api = f.server.URL
	g.uploads = f.server.URL
	g.client = f.server.Client()
	g.client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return f, g
}

func TestGitHubLostUploadAcknowledgement(t *testing.T) {
	for _, tc := range []struct {
		mode              string
		wantError         string
		checks, downloads int
	}{
		{"timeout", "", 1, 1},
		{"delayed", "", 2, 1},
		{"http502", "", 1, 1},
		{"truncated", "", 1, 1},
		{"denied", "附件上传失败（HTTP 403）", 0, 0},
		{"check-failed", "附件上传确认：连接或等待响应超时，核对草稿失败", 0, 0},
		{"draft-failed", "创建备份草稿失败", 0, 0},
		{"wrong-draft", "远端草稿与本次备份不一致", 1, 0},
		{"extra-asset", "附件列表", 1, 0},
		{"wrong-size", "附件大小", 1, 0},
		{"wrong-digest", "附件校验不一致", 1, 0},
		{"corrupt", "远端备份下载校验失败", 1, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f, g := fakeClient(t)
			f.denyUpload = tc.mode == "denied"
			f.corrupt = tc.mode == "corrupt"
			checks, downloads, posts := 0, 0, 0
			f.onDraftRead = func(d *release) {
				checks++
				switch tc.mode {
				case "wrong-draft":
					d.Tag = "different"
				case "extra-asset":
					d.Assets = append(d.Assets, asset{ID: 222, Name: "other"})
				case "delayed":
					if checks == 1 {
						d.Assets[0].State = "starter"
					}
				case "wrong-size":
					d.Assets[0].Size++
				case "wrong-digest":
					d.Assets[0].Digest = "sha256:incorrect"
				}
			}
			transport := g.client.Transport
			g.client.Transport = downloadRoundTrip(func(r *http.Request) (*http.Response, error) {
				if tc.mode == "check-failed" && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/releases/999") {
					return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
				}
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/assets/111") {
					downloads++
				}
				if r.Method == http.MethodPost && tc.mode == "draft-failed" {
					r.Body.Close()
					return nil, context.DeadlineExceeded
				}
				resp, err := transport.RoundTrip(r)
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/assets") {
					return resp, err
				}
				posts++
				if err != nil || f.denyUpload {
					return resp, err
				}
				// Server has accepted all bytes. Lose the acknowledgement in transit.
				resp.Body.Close()
				resp.Body = io.NopCloser(strings.NewReader("{"))
				switch tc.mode {
				case "http502":
					resp.StatusCode = 502
					return resp, nil
				case "truncated":
					return resp, nil
				default:
					return nil, context.DeadlineExceeded
				}
			})
			file := filepath.Join(t.TempDir(), archiveName)
			if err := os.WriteFile(file, []byte("already encrypted"), 0600); err != nil {
				t.Fatal(err)
			}
			_, _, _, err := g.Upload(t.Context(), Config{Repository: "owner/private", Instance: "0123456789abcdef"}, file, "tag")
			if tc.wantError == "" {
				if err != nil || f.active.Draft || len(f.rows) != 1 {
					t.Fatalf("expected one verified publication: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) || len(f.rows) != 0 || len(f.deleted) != 0 {
				t.Fatalf("expected %q and no publish/cleanup; got %v", tc.wantError, err)
			}
			if err != nil && tc.mode != "corrupt" && strings.Contains(err.Error(), "下载校验失败") {
				t.Fatalf("misleading upload error: %v", err)
			}
			if f.created > 1 || posts > 1 || checks != tc.checks || downloads != tc.downloads {
				t.Fatalf("drafts=%d uploads=%d checks=%d downloads=%d", f.created, posts, checks, downloads)
			}
		})
	}
}

func TestGitHubPrivateUploadDownloadVerificationAndScopedRetention(t *testing.T) {
	f, g := fakeClient(t)
	c := Config{Repository: "owner/private", Instance: "0123456789abcdef", Retain: 2}
	for i := 1; i <= 3; i++ {
		tag := fmt.Sprintf("%s%s-2026100%dT030000Z-abcdef12", releaseTagPrefix, c.Instance, i)
		f.rows = append(f.rows, release{ID: int64(i), Tag: tag, Body: releaseMarker + "\nInstance: " + c.Instance + "\n", Assets: []asset{{Name: archiveName, State: "uploaded", Size: 10}}})
	}
	f.rows = append(f.rows, release{ID: 20, Tag: "v1.0", Body: "software release"}, release{ID: 21, Tag: releaseTagPrefix + "1111111111111111-20261001T030000Z-abcdef12", Body: releaseMarker + "\nInstance: 1111111111111111\n"}, release{ID: 22, Tag: releaseTagPrefix + c.Instance + "-20260901T030000Z-abcdef12", Body: releaseMarker + "\nInstance: " + c.Instance + "\n", Draft: true})
	file := filepath.Join(t.TempDir(), "backup")
	_ = os.WriteFile(file, []byte("already-encrypted-file"), 0o600)
	tag := releaseTagPrefix + c.Instance + "-20261005T030000Z-123456ab"
	link, size, sha, err := g.Upload(t.Context(), c, file, tag)
	if err != nil || size != 22 || sha == "" || !strings.HasSuffix(link, tag) {
		t.Fatalf("upload link=%s size=%d err=%v", link, size, err)
	}
	if len(f.active.Assets) != 1 || f.active.Assets[0].Name != archiveName {
		t.Fatal("backup must not upload a restore script")
	}
	if !strings.HasPrefix(f.title, "门户备份 ") || !strings.HasPrefix(f.active.Body, releaseMarker+"\n") || strings.Contains(f.title+f.active.Body, "lightweight") || strings.Contains(f.title, "轻量") {
		t.Fatal("new release must use updated title and description")
	}
	if err = g.Retain(t.Context(), c, tag); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 4 {
		t.Fatalf("deleted=%v", f.deleted)
	}
	for _, p := range f.deleted {
		if strings.Contains(p, "/20") || strings.Contains(p, "/21") || strings.Contains(p, "/22") {
			t.Fatal("deleted unrelated release")
		}
	}
	if !strings.HasSuffix(f.deleted[0], "/2") || !strings.HasSuffix(f.deleted[2], "/1") {
		t.Fatal("retention did not delete oldest own backups")
	}
}

func TestRetentionOrdersCurrentBackupsAndIgnoresOtherFormats(t *testing.T) {
	f, g := fakeClient(t)
	c := Config{Repository: "owner/private", Instance: "0123456789abcdef", Retain: 3}
	for i := 0; i < 4; i++ {
		f.rows = append(f.rows, release{ID: int64(i + 1), Tag: fmt.Sprintf("%s%s-2026100%dT030000Z-abcdef12", releaseTagPrefix, c.Instance, i+1), Body: releaseMarker + "\nInstance: " + c.Instance + "\n", Assets: []asset{{Name: archiveName, State: "uploaded", Size: 10}}})
	}
	newest := releaseTagPrefix + c.Instance + "-20261005T030000Z-abcdef12"
	f.rows = append(f.rows, release{ID: 5, Tag: newest, Body: releaseMarker + "\nInstance: " + c.Instance + "\n", Assets: []asset{{Name: archiveName, State: "uploaded", Size: 10}}})
	for _, r := range []release{
		{ID: 10, Tag: releaseTagPrefix + c.Instance + "-20260901T030000Z-abcdef12", Body: "software release", Assets: []asset{{Name: archiveName, State: "uploaded", Size: 10}}},
		{ID: 11, Tag: "portal-light-" + c.Instance + "-20260902T030000Z-abcdef12", Body: "CLIProxy Portal lightweight backup v1" + "\nInstance: " + c.Instance + "\n", Assets: []asset{{Name: "lightweight.cbackup", State: "uploaded", Size: 10}}},
		{ID: 13, Tag: releaseTagPrefix + c.Instance + "-20260902T040000Z-abcdef12", Body: "CLIProxy Portal backup v1\nInstance: " + c.Instance + "\n", Assets: []asset{{Name: archiveName, State: "uploaded", Size: 10}}},
		{ID: 12, Tag: releaseTagPrefix + c.Instance + "-20260903T030000Z-abcdef12", Body: releaseMarker + "\nInstance: " + c.Instance + "\n", Assets: []asset{{Name: archiveName, State: "new", Size: 10}}},
	} {
		f.rows = append(f.rows, r)
	}
	if err := g.Retain(t.Context(), c, newest); err != nil {
		t.Fatal(err)
	}
	if len(f.deleted) != 4 || !strings.HasSuffix(f.deleted[0], "/2") || !strings.HasSuffix(f.deleted[2], "/1") {
		t.Fatalf("must retain dates 5, 4, 3 and ignore other formats: %v", f.deleted)
	}
	f.deleted = nil
	if err := g.Retain(t.Context(), c, releaseTagPrefix+c.Instance+"-20261006T030000Z-abcdef12"); err == nil || len(f.deleted) != 0 {
		t.Fatal("missing newest backup must not delete anything")
	}
}

func TestPublicRepositoryCorruptDownloadsAndUploadErrorsFailClosed(t *testing.T) {
	for _, mode := range []string{"public", "corrupt", "denied"} {
		t.Run(mode, func(t *testing.T) {
			f, g := fakeClient(t)
			f.private = mode != "public"
			f.corrupt = mode == "corrupt"
			f.denyUpload = mode == "denied"
			file := filepath.Join(t.TempDir(), "backup")
			_ = os.WriteFile(file, []byte("encrypted-data"), 0o600)
			_, _, _, err := g.Upload(t.Context(), Config{Repository: "owner/private", Instance: "0123456789abcdef"}, file, "tag")
			if err == nil || strings.Contains(err.Error(), "private-secret") || strings.Contains(err.Error(), g.token) {
				t.Fatalf("unsafe error %v", err)
			}
			if mode == "public" && f.created != 0 {
				t.Fatal("wrote public repository")
			}
			if len(f.deleted) != 0 || !f.active.Draft && mode != "public" {
				t.Fatal("unverified upload published or deleted old backups")
			}
		})
	}
}

func TestRunnerManualAndWeeklyJobsPersistSuccessAndFailure(t *testing.T) {
	sources, _ := fixture(t)
	dir := t.TempDir()
	key, err := EnsureKey(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = key
	instance, _ := NewInstance()
	c := Config{Enabled: true, Repository: "owner/private", Hour: 3, Weekday: 1, Retain: 3, KeySaved: true, Instance: instance}
	if err = SaveConfig(dir, c); err != nil {
		t.Fatal(err)
	}
	if err = SaveToken(dir, "test-only-secret-token"); err != nil {
		t.Fatal(err)
	}
	sourcesFile := filepath.Join(t.TempDir(), "sources.json")
	if err = runnerSources(t, sourcesFile, sources); err != nil {
		t.Fatal(err)
	}
	f, g := fakeClient(t)
	newClient := func(string) *GitHub { return g }
	now := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC) // 08:00 Shanghai
	if err = tick(context.Background(), dir, sourcesFile, now, newClient); err != nil {
		t.Fatal(err)
	}
	status, err := LoadStatus(dir)
	if err != nil || status.Running || status.LastSuccessAt.IsZero() || status.Size == 0 || status.LastAttemptDay != "2026-10-05" {
		t.Fatalf("status=%+v err=%v", status, err)
	}
	if status.Phase != "" || status.TotalDurationMS <= 0 || len(status.StageDurationMS) != 8 {
		t.Fatalf("missing stage metrics: %+v", status)
	}
	for _, stage := range []string{"preflight", "snapshot", "compress_encrypt", "local_verify", "upload", "download_verify", "publish", "retention"} {
		if _, ok := status.StageDurationMS[stage]; !ok {
			t.Fatalf("missing stage %s", stage)
		}
	}
	if err = tick(t.Context(), dir, sourcesFile, now.Add(time.Hour), newClient); err != nil || f.created != 1 {
		t.Fatal("same day retried scheduled backup")
	}
	_ = Request(dir)
	f.corrupt = true
	if err = tick(t.Context(), dir, sourcesFile, now.Add(2*time.Hour), newClient); err == nil {
		t.Fatal("corrupt remote backup accepted")
	}
	failed, _ := LoadStatus(dir)
	if failed.Running || !failed.LastSuccessAt.Equal(status.LastSuccessAt) || failed.ReleaseURL != status.ReleaseURL || !strings.Contains(failed.Message, "失败") || Pending(dir) {
		t.Fatal("failure lost successful history or left running state")
	}
	if failed.Phase != "download_verify" || len(failed.StageDurationMS) != 6 {
		t.Fatalf("failed-stage metrics or reset incorrect: %+v", failed)
	}
	if _, err = os.Stat(filepath.Join(dir, "runner.lock")); !os.IsNotExist(err) {
		t.Fatal("runner lock not cleaned")
	}
	children, _ := os.ReadDir(dir)
	for _, child := range children {
		if strings.HasPrefix(child.Name(), ".job-") {
			t.Fatal("plaintext job directory not cleaned")
		}
	}
	if len(f.deleted) != 0 {
		t.Fatal("failure pruned old backups")
	}
	if RunnerSeen(dir).IsZero() {
		t.Fatal("runner heartbeat missing")
	}
}

func TestRunnerReleasesVerifiedDatabasesBeforeUpload(t *testing.T) {
	sources, _ := fixture(t)
	dir := t.TempDir()
	if _, err := EnsureKey(dir); err != nil {
		t.Fatal(err)
	}
	c := Config{Enabled: true, Repository: "owner/private", Hour: 3, Weekday: 1, Retain: 3, KeySaved: true, Instance: "0123456789abcdef"}
	if err := SaveConfig(dir, c); err != nil {
		t.Fatal(err)
	}
	if err := SaveToken(dir, "test-only-secret-token"); err != nil {
		t.Fatal(err)
	}
	sourcesFile := filepath.Join(t.TempDir(), "sources.json")
	if err := runnerSources(t, sourcesFile, sources); err != nil {
		t.Fatal(err)
	}
	f, g := fakeClient(t)
	checked := false
	f.onUpload = func() {
		checked = true
		jobs, err := filepath.Glob(filepath.Join(dir, ".job-*"))
		if err != nil || len(jobs) != 1 {
			t.Errorf("unexpected upload workspace: %v %v", jobs, err)
			return
		}
		entries, err := os.ReadDir(jobs[0])
		if err != nil || len(entries) != 1 || entries[0].Name() != archiveName {
			t.Errorf("snapshot or verified plaintext retained during upload: %v %v", entries, err)
		}
		status, err := LoadStatus(dir)
		if err != nil {
			t.Error(err)
		} else if _, ok := status.StageDurationMS["local_verify"]; !ok {
			t.Error("uploaded before local recovery verification")
		}
	}
	now := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
	if err := tick(t.Context(), dir, sourcesFile, now, func(string) *GitHub { return g }); err != nil {
		t.Fatal(err)
	}
	if !checked || len(f.archive) == 0 {
		t.Fatal("upload observation not exercised")
	}
}

func TestNoCredentialRedirectLeaks(t *testing.T) {
	g := NewGitHub("test-only-secret-token")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://attacker.example/steal", 302)
	}))
	defer server.Close()
	g.api = server.URL
	if err := g.verifyAsset(t.Context(), "owner/private", 1, Entry{Size: 1, SHA256: strconv.Itoa(1)}); err == nil {
		t.Fatal("unsafe download redirect accepted")
	}
	var encrypted bytes.Buffer
	if err := Encrypt(&encrypted, strings.NewReader("private"), bytes.Repeat([]byte{5}, 32)); err != nil {
		t.Fatal(err)
	}
}
