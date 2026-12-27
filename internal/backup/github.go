package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type GitHub struct {
	client              *http.Client
	api                 string
	uploads             string
	token               string
	downloadIdleTimeout time.Duration
}

type release struct {
	ID     int64   `json:"id"`
	Tag    string  `json:"tag_name"`
	Body   string  `json:"body"`
	Draft  bool    `json:"draft"`
	URL    string  `json:"html_url"`
	Assets []asset `json:"assets"`
}

type asset struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	State  string `json:"state"`
	Digest string `json:"digest"`
}

var errUploadUnconfirmed = errors.New("未收到 GitHub 附件上传确认")

func NewGitHub(token string) *GitHub {
	client := downloadClient(&http.Client{Timeout: 10 * time.Minute}, false)
	return &GitHub{client: client, api: "https://api.github.com", uploads: "https://uploads.github.com", token: token}
}

func (g *GitHub) request(ctx context.Context, method, target, contentType string, body io.Reader, length int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, errors.New("GitHub 请求无效")
	}
	req.ContentLength = length
	req.Header.Set("Authorization", "Bearer "+g.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "CLIProxy-Portal-Backup")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	client := *g.client
	// Uploads retain the large-file budget; small API responses must not hold
	// publication/retention for ten minutes on a silent connection.
	upload := method == http.MethodPost && contentType == "application/octet-stream"
	if !upload && (client.Timeout == 0 || client.Timeout > 30*time.Second) {
		client.Timeout = 30 * time.Second
	}
	attempts := 1
	if method == http.MethodGet && (length == 0 || req.GetBody != nil) {
		attempts = 3
	}
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 && req.GetBody != nil {
			req.Body, err = req.GetBody()
			if err != nil {
				return nil, errors.New("GitHub 请求无法安全重试")
			}
		}
		// This job performs requests serially. Fresh connections also protect
		// the API request after an upload or full download left its pool idle.
		client.CloseIdleConnections()
		resp, err := client.Do(req)
		if err == nil {
			return resp, nil
		}
		reason, retry := githubNetworkReason(err)
		if upload {
			if ctx.Err() != nil {
				return nil, errors.New("GitHub 附件上传已取消或超过总时限")
			}
			if retry {
				return nil, fmt.Errorf("%w：%s", errUploadUnconfirmed, reason)
			}
			return nil, fmt.Errorf("GitHub 附件上传失败：%s", reason)
		}
		if ctx.Err() != nil || !retry || attempt == attempts {
			return nil, fmt.Errorf("GitHub 管理接口请求失败：%s（请求 %s，已尝试 %d 次）", reason, method, attempt)
		}
		log.Printf("backup github api retry method=%s attempt=%d reason=%s", method, attempt, reason)
		timer := time.NewTimer(time.Duration(attempt) * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.New("GitHub 请求已取消")
		case <-timer.C:
		}
	}
	return nil, errors.New("无法连接 GitHub")
}

func (g *GitHub) json(ctx context.Context, method, endpoint string, payload, result any, status int) error {
	var b []byte
	var err error
	if payload != nil {
		b, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}
	resp, err := g.request(ctx, method, g.api+endpoint, "application/json", bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != status {
		return fmt.Errorf("GitHub 操作失败（HTTP %d），请检查仓库初始化、令牌权限及有效期", resp.StatusCode)
	}
	if result != nil {
		if err = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(result); err != nil {
			return errors.New("GitHub 返回数据无效")
		}
	}
	return nil
}

func (g *GitHub) CheckPrivate(ctx context.Context, repository string) error {
	if !repositoryPattern.MatchString(repository) {
		return errors.New("仓库格式无效")
	}
	var repo struct {
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
		Archived bool   `json:"archived"`
		Disabled bool   `json:"disabled"`
	}
	if err := g.json(ctx, http.MethodGet, "/repos/"+repository, nil, &repo, http.StatusOK); err != nil {
		return err
	}
	if !strings.EqualFold(repo.FullName, repository) || !repo.Private || repo.Archived || repo.Disabled {
		return errors.New("只允许上传到可用的 GitHub 私有仓库；公开、归档或已转移的仓库会被拒绝")
	}
	return nil
}

func (g *GitHub) Upload(ctx context.Context, c Config, file, tag string) (string, int64, string, error) {
	return g.upload(ctx, c, file, tag, nil)
}

func (g *GitHub) upload(ctx context.Context, c Config, file, tag string, stages *stageHooks) (string, int64, string, error) {
	finishUpload := stages.start("upload")
	defer finishUpload()
	if err := g.CheckPrivate(ctx, c.Repository); err != nil {
		return "", 0, "", err
	}
	entry, err := describe(file, archiveName, false)
	if err != nil {
		return "", 0, "", err
	}
	if entry.Size >= 2<<30 {
		return "", 0, "", errors.New("备份文件超过 GitHub Release 单文件限制")
	}
	var r release
	body := releaseMarker + "\nInstance: " + c.Instance + "\nSHA256: " + entry.SHA256 + "\nEncrypted bytes: " + strconv.FormatInt(entry.Size, 10)
	err = g.json(ctx, http.MethodPost, "/repos/"+c.Repository+"/releases", map[string]any{"tag_name": tag, "name": "门户备份 " + time.Now().UTC().Format(time.RFC3339), "body": body, "draft": true, "make_latest": "false"}, &r, http.StatusCreated)
	if err != nil {
		return "", 0, "", fmt.Errorf("创建备份草稿失败：%w", err)
	}
	if r.ID <= 0 || r.Tag != tag || !r.Draft || r.Body != body {
		return "", 0, "", errors.New("GitHub 备份草稿返回数据无效")
	}
	// Repository privacy is rechecked immediately before sending encrypted data.
	if err = g.CheckPrivate(ctx, c.Repository); err != nil {
		return "", 0, "", err
	}
	f, err := os.Open(file)
	if err != nil {
		return "", 0, "", err
	}
	uploaded, uploadErr := g.uploadAsset(ctx, c.Repository, r.ID, archiveName, f, entry.Size)
	_ = f.Close()
	if uploadErr != nil {
		if !errors.Is(uploadErr, errUploadUnconfirmed) || ctx.Err() != nil {
			return "", 0, "", uploadErr
		}
		// A lost POST response is not proof of a failed write. Look up only
		// this draft and never repeat the upload or create another release.
		log.Printf("backup checking draft after upload: %v", uploadErr)
		if stages != nil && stages.confirmingUpload != nil {
			stages.confirmingUpload()
		}
		uploaded, err = g.confirmUpload(ctx, c.Repository, r)
		if err != nil {
			return "", 0, "", fmt.Errorf("%w，核对草稿失败：%v", uploadErr, err)
		}
	}
	if uploaded.ID <= 0 || uploaded.Name != archiveName || uploaded.Size != entry.Size || uploaded.State != "uploaded" {
		return "", 0, "", errors.New("GitHub 附件大小或上传状态不一致")
	}
	if uploaded.Digest != "" && uploaded.Digest != "sha256:"+entry.SHA256 {
		return "", 0, "", errors.New("GitHub 附件校验不一致")
	}
	finishUpload()
	finishDownload := stages.start("download_verify")
	defer finishDownload()
	// Download and hash the encrypted asset, not just its upload response.
	if err = g.verifyAssetProgress(ctx, c.Repository, uploaded.ID, entry, stages); err != nil {
		return "", 0, "", err
	}
	finishDownload()
	finishPublish := stages.start("publish")
	defer finishPublish()
	link, err := g.publish(ctx, c.Repository, r)
	if err != nil {
		return "", 0, "", err
	}
	return link, entry.Size, entry.SHA256, nil
}

func (g *GitHub) publish(ctx context.Context, repo string, draft release) (string, error) {
	if err := g.CheckPrivate(ctx, repo); err != nil {
		return "", err
	}
	var published release
	if err := g.json(ctx, http.MethodPatch, "/repos/"+repo+"/releases/"+strconv.FormatInt(draft.ID, 10), map[string]any{"draft": false, "make_latest": "false"}, &published, http.StatusOK); err != nil {
		return "", fmt.Errorf("发布已验证备份失败：%w", err)
	}
	if published.ID != draft.ID || published.Tag != draft.Tag || published.Draft || !strings.HasPrefix(published.URL, "https://github.com/"+repo+"/releases/") {
		return "", errors.New("GitHub 备份发布返回数据无效")
	}
	return published.URL, nil
}

func (g *GitHub) uploadAsset(ctx context.Context, repository string, releaseID int64, name string, body io.Reader, size int64) (asset, error) {
	endpoint := g.uploads + "/repos/" + repository + "/releases/" + strconv.FormatInt(releaseID, 10) + "/assets?name=" + url.QueryEscape(name)
	resp, err := g.request(ctx, http.MethodPost, endpoint, "application/octet-stream", body, size)
	if err != nil {
		return asset{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
		return asset{}, fmt.Errorf("%w（HTTP %d）", errUploadUnconfirmed, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusCreated {
		return asset{}, fmt.Errorf("GitHub 附件上传失败（HTTP %d）", resp.StatusCode)
	}
	var a asset
	if err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil || a.ID <= 0 {
		return asset{}, fmt.Errorf("%w：上传响应不完整", errUploadUnconfirmed)
	}
	return a, nil
}

// GitHub can briefly show no asset or a "starter" while committing an
// upload. The caller still checks size, digest and every downloaded byte.
func (g *GitHub) confirmUpload(ctx context.Context, repo string, draft release) (asset, error) {
	endpoint := "/repos/" + repo + "/releases/" + strconv.FormatInt(draft.ID, 10)
	for _, delay := range []time.Duration{0, 2 * time.Second, 5 * time.Second, 8 * time.Second} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return asset{}, errors.New("核对上传结果已取消或超过总时限")
			case <-time.After(delay):
			}
		}
		var current release
		if err := g.json(ctx, http.MethodGet, endpoint, nil, &current, http.StatusOK); err != nil {
			return asset{}, err
		}
		if !current.Draft || current.ID != draft.ID || current.Tag != draft.Tag || current.Body != draft.Body {
			return asset{}, errors.New("远端草稿与本次备份不一致")
		}
		if len(current.Assets) == 0 {
			continue
		}
		if len(current.Assets) != 1 || current.Assets[0].Name != archiveName {
			return asset{}, errors.New("远端草稿的附件列表与本次备份不一致")
		}
		if current.Assets[0].State == "uploaded" {
			return current.Assets[0], nil
		}
	}
	return asset{}, errors.New("未找到上传完成的备份附件，已保留旧备份")
}

// Retain only touches complete releases belonging to this installation. It is
// called after a new backup is downloaded and verified; unrelated releases stay.
func (g *GitHub) Retain(ctx context.Context, c Config, newestTag string) error {
	if c.Retain < 1 || c.Retain > 30 || !instancePattern.MatchString(c.Instance) {
		return errors.New("旧备份保留设置无效")
	}
	if err := g.CheckPrivate(ctx, c.Repository); err != nil {
		return err
	}
	pattern := regexp.MustCompile(`^` + regexp.QuoteMeta(releaseTagPrefix) + regexp.QuoteMeta(c.Instance) + `-([0-9]{8}T[0-9]{6}Z)-[a-f0-9]{8}$`)
	if !pattern.MatchString(newestTag) {
		return errors.New("当前备份标识无效，已跳过旧备份清理")
	}
	var ours []release
	timestamps := map[string]string{}
	newestFound := false
	completeListing := false
	for page := 1; page <= 20; page++ {
		var rows []release
		if err := g.json(ctx, http.MethodGet, "/repos/"+c.Repository+"/releases?per_page=100&page="+strconv.Itoa(page), nil, &rows, http.StatusOK); err != nil {
			return err
		}
		for _, r := range rows {
			match := pattern.FindStringSubmatch(r.Tag)
			marked := strings.HasPrefix(r.Body, releaseMarker+"\nInstance: "+c.Instance+"\n")
			if r.ID <= 0 || r.Draft || len(match) != 2 || !marked {
				continue
			}
			complete := false
			for _, a := range r.Assets {
				if a.Name == archiveName && a.State == "uploaded" && a.Size > 0 {
					complete = true
				}
			}
			if complete {
				ours = append(ours, r)
				timestamps[r.Tag] = match[1]
				newestFound = newestFound || r.Tag == newestTag
			}
		}
		if len(rows) < 100 {
			completeListing = true
			break
		}
	}
	if !completeListing {
		return errors.New("发布记录过多，已跳过旧备份清理")
	}
	if !newestFound {
		return errors.New("未找到已发布的当前备份，已跳过旧备份清理")
	}
	sort.Slice(ours, func(i, j int) bool {
		if ours[i].Tag == ours[j].Tag {
			return false
		}
		if ours[i].Tag == newestTag {
			return true
		}
		if ours[j].Tag == newestTag {
			return false
		}
		if timestamps[ours[i].Tag] != timestamps[ours[j].Tag] {
			return timestamps[ours[i].Tag] > timestamps[ours[j].Tag]
		}
		return ours[i].Tag > ours[j].Tag
	})
	for i := c.Retain; i < len(ours); i++ {
		r := ours[i]
		if err := g.json(ctx, http.MethodDelete, "/repos/"+c.Repository+"/releases/"+strconv.FormatInt(r.ID, 10), nil, nil, http.StatusNoContent); err != nil {
			return err
		}
		if err := g.json(ctx, http.MethodDelete, "/repos/"+c.Repository+"/git/refs/tags/"+r.Tag, nil, nil, http.StatusNoContent); err != nil {
			return err
		}
	}
	return nil
}
