// api.go —— 360 亿方云开放平台 API（仅标准库）
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const defaultBase = "https://open.fangcloud.com"

type RemoteItem struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	IsDir    bool   `json:"-"`
	Size     int64  `json:"size"`
	Created  int64  `json:"created_at"`
	Modified int64  `json:"modified_at"`
	Version  string `json:"file_version_key"`
}

type APIError struct {
	Status int
	Code   string
	Msg    string
	Path   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("[%d] %s: %s (%s)", e.Status, e.Code, e.Msg, e.Path)
}

type Client struct {
	Token string
	Base  string
	HTTP  *http.Client
}

func NewClient(token, base string) *Client {
	if base == "" {
		base = defaultBase
	}
	return &Client{
		Token: token,
		Base:  strings.TrimRight(base, "/"),
		HTTP:  &http.Client{Timeout: 10 * time.Minute},
	}
}

func (c *Client) newReq(method, fullURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, fullURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Fang-App", "aiknowcli")
	req.Header.Set("X-Fang-Version", "1.0.8")
	req.Header.Set("X-Fang-Source", "cli")
	req.Header.Set("User-Agent", "ohedu-sync/1.0")
	return req, nil
}

func parseAPIError(status int, b []byte, path string) error {
	e := &APIError{Status: status, Code: "http_error", Path: path}
	var j struct {
		Errors []struct {
			Code string `json:"code"`
			Msg  string `json:"msg"`
		} `json:"errors"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &j) == nil {
		if len(j.Errors) > 0 {
			e.Code, e.Msg = j.Errors[0].Code, j.Errors[0].Msg
		} else {
			if j.Error != "" {
				e.Code = j.Error
			}
			e.Msg = j.Message
		}
	}
	if e.Msg == "" {
		e.Msg = strings.TrimSpace(string(b))
		if len(e.Msg) > 200 {
			e.Msg = e.Msg[:200]
		}
	}
	return e
}

// do 调用开放平台 JSON 接口。body 非 nil 时按 JSON 发送；out 非 nil 时解析返回。
func (c *Client) do(method, path string, query url.Values, body any, out any) error {
	u := c.Base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		var rc io.Reader = rdr
		if body != nil {
			b, _ := json.Marshal(body)
			rc = bytes.NewReader(b)
		}
		req, err := c.newReq(method, u, rc)
		if err != nil {
			return err
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		payload, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode >= 400 {
			apiErr := parseAPIError(resp.StatusCode, payload, path)
			lastErr = apiErr
			ae := apiErr.(*APIError)
			if (ae.Status == 429 || ae.Status >= 500) && attempt < 2 {
				time.Sleep(time.Duration(attempt+1) * time.Second)
				continue
			}
			return apiErr
		}
		if out != nil && len(payload) > 0 {
			if err := json.Unmarshal(payload, out); err != nil {
				return fmt.Errorf("解析 %s 返回失败: %w", path, err)
			}
		}
		return nil
	}
	return lastErr
}

func (c *Client) UserInfo() (name, ent string, err error) {
	var d struct {
		Name       string `json:"name"`
		Enterprise struct {
			Name string `json:"name"`
		} `json:"enterprise"`
	}
	err = c.do("GET", "/api/v2/user/info", nil, nil, &d)
	return d.Name, d.Enterprise.Name, err
}

func (c *Client) listPage(parentID int64, page int) (folders, files []RemoteItem, pageCount int, err error) {
	var d struct {
		Folders   []RemoteItem `json:"folders"`
		Files     []RemoteItem `json:"files"`
		PageCount int          `json:"page_count"`
	}
	var path string
	if parentID == 0 {
		path = "/api/v2/folder/personal_items"
	} else {
		path = fmt.Sprintf("/api/v2/folder/%d/children", parentID)
	}
	q := url.Values{
		"page_id":       {fmt.Sprint(page)},
		"page_capacity": {"100"},
	}
	if err = c.do("GET", path, q, nil, &d); err != nil {
		return nil, nil, 0, err
	}
	for i := range d.Folders {
		d.Folders[i].IsDir = true
	}
	return d.Folders, d.Files, d.PageCount, nil
}

// ListChildren 返回某目录下全部文件夹和文件（自动翻页）。parentID=0 为个人空间根目录。
func (c *Client) ListChildren(parentID int64) (folders, files []RemoteItem, err error) {
	for page := 0; page < 500; page++ {
		fo, fi, pc, e := c.listPage(parentID, page)
		if e != nil {
			return nil, nil, e
		}
		folders = append(folders, fo...)
		files = append(files, fi...)
		if pc == 0 || page+1 >= pc {
			break
		}
	}
	return folders, files, nil
}

func (c *Client) FileInfo(fileID int64) (RemoteItem, error) {
	var it RemoteItem
	if err := c.do("GET", fmt.Sprintf("/api/v2/file/%d/info_v2", fileID), nil, nil, &it); err != nil {
		return it, err
	}
	it.IsDir = false
	return it, nil
}

func (c *Client) DownloadURL(fileID int64) (string, error) {
	var d struct {
		DownloadURL string `json:"download_url"`
	}
	if err := c.do("GET", fmt.Sprintf("/api/v2/file/%d/download_v2", fileID), nil, nil, &d); err != nil {
		return "", err
	}
	if d.DownloadURL == "" {
		return "", &APIError{Status: 500, Code: "no_download_url", Msg: "下载接口未返回 download_url"}
	}
	return d.DownloadURL, nil
}

// Download 把云端文件流式下载到 localPath（先写 .ohedu-part 再改名），返回字节数。
func (c *Client) Download(fileID int64, localPath string) (int64, error) {
	u, err := c.DownloadURL(fileID)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "ohedu-sync/1.0")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return 0, fmt.Errorf("下载失败 HTTP %d", resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return 0, err
	}
	tmp := localPath + ".ohedu-part"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	cerr := f.Close()
	if err != nil {
		os.Remove(tmp)
		return n, err
	}
	if cerr != nil {
		os.Remove(tmp)
		return n, cerr
	}
	if err := os.Rename(tmp, localPath); err != nil {
		os.Remove(tmp)
		return n, err
	}
	return n, nil
}

func mimeOf(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".txt", ".md", ".log", ".csv":
		return "text/plain"
	case ".json":
		return "application/json"
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".mp4":
		return "video/mp4"
	case ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}
	return "application/octet-stream"
}

// postPresign 把本地文件以 multipart/form-data（字段名 file）流式 POST 到预签名地址。
func (c *Client) postPresign(presign, localPath, filename string) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var head bytes.Buffer
	head.WriteString("--" + multipartBoundary + "\r\n")
	head.WriteString(fmt.Sprintf("Content-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\n", escapeQuotes(filename)))
	head.WriteString("Content-Type: " + mimeOf(filename) + "\r\n\r\n")
	tail := "\r\n--" + multipartBoundary + "--\r\n"
	total := int64(head.Len()) + st.Size() + int64(len(tail))

	body := io.MultiReader(bytes.NewReader(head.Bytes()), f, strings.NewReader(tail))
	req, err := http.NewRequest("POST", presign, body)
	if err != nil {
		return err
	}
	req.ContentLength = total
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+multipartBoundary)
	req.Header.Set("User-Agent", "ohedu-sync/1.0")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return &APIError{Status: resp.StatusCode, Code: "upload_failed", Msg: strings.TrimSpace(string(b))}
	}
	return nil
}

const multipartBoundary = "----oheduSync7MA4YWxkTrZu0gW"

func escapeQuotes(s string) string {
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(s)
}

// UploadNew 上传新文件到 parentID 下，返回新文件条目。
func (c *Client) UploadNew(parentID int64, name, localPath string) (RemoteItem, error) {
	var d struct {
		PresignURL string `json:"presign_url"`
	}
	body := map[string]any{"parent_id": parentID, "name": name, "upload_type": "api"}
	if err := c.do("POST", "/api/v2/file/upload_v2", nil, body, &d); err != nil {
		return RemoteItem{}, err
	}
	if d.PresignURL == "" {
		return RemoteItem{}, &APIError{Status: 500, Code: "no_presign_url", Msg: "上传接口未返回 presign_url"}
	}
	if err := c.postPresign(d.PresignURL, localPath, name); err != nil {
		return RemoteItem{}, err
	}
	folders, files, err := c.ListChildren(parentID)
	_ = folders
	if err != nil {
		return RemoteItem{}, err
	}
	for _, f := range files {
		if f.Name == name {
			return f, nil
		}
	}
	return RemoteItem{}, &APIError{Status: 500, Code: "upload_not_found", Msg: "上传后未在目录中找到 " + name}
}

// UploadVersion 给已有文件上传新版本（覆盖）。返回刷新后的文件条目。
func (c *Client) UploadVersion(fileID int64, name, localPath string) (RemoteItem, error) {
	var d struct {
		PresignURL string `json:"presign_url"`
	}
	body := map[string]any{"name": name, "upload_type": "api", "remark": "ohedu-sync update"}
	if err := c.do("POST", fmt.Sprintf("/api/v2/file/%d/new_version_v2", fileID), nil, body, &d); err != nil {
		return RemoteItem{}, err
	}
	if d.PresignURL == "" {
		return RemoteItem{}, &APIError{Status: 500, Code: "no_presign_url", Msg: "上传接口未返回 presign_url"}
	}
	if err := c.postPresign(d.PresignURL, localPath, name); err != nil {
		return RemoteItem{}, err
	}
	it, err := c.FileInfo(fileID)
	if err != nil {
		return RemoteItem{ID: fileID, Name: name, Size: fileSize(localPath), Modified: time.Now().Unix()}, nil
	}
	if it.Name == "" {
		it.Name = name
	}
	return it, nil
}

func (c *Client) Mkdir(parentID int64, name string) (RemoteItem, error) {
	var d struct {
		ID        int64 `json:"id"`
		CreatedAt int64 `json:"created_at"`
	}
	if err := c.do("POST", "/api/v2/folder/create_v2", nil, map[string]any{"name": name, "parent_id": parentID}, &d); err != nil {
		return RemoteItem{}, err
	}
	return RemoteItem{ID: d.ID, Name: name, IsDir: true, Created: d.CreatedAt, Modified: d.CreatedAt}, nil
}

func (c *Client) Delete(id int64, isDir bool) error {
	p := fmt.Sprintf("/api/v2/file/%d/delete", id)
	if isDir {
		p = fmt.Sprintf("/api/v2/folder/%d/delete", id)
	}
	return c.do("POST", p, nil, map[string]any{}, nil)
}

func (c *Client) Move(id int64, isDir bool, targetFolderID int64) error {
	p := fmt.Sprintf("/api/v2/file/%d/move", id)
	if isDir {
		p = fmt.Sprintf("/api/v2/folder/%d/move", id)
	}
	return c.do("POST", p, nil, map[string]any{"target_folder_id": targetFolderID}, nil)
}

func (c *Client) Rename(id int64, isDir bool, newName string) error {
	p := fmt.Sprintf("/api/v2/file/%d/update", id)
	if isDir {
		p = fmt.Sprintf("/api/v2/folder/%d/update", id)
	}
	return c.do("POST", p, nil, map[string]any{"name": newName}, nil)
}

func (c *Client) CopyFile(id, targetFolderID int64) error {
	return c.do("POST", fmt.Sprintf("/api/v2/file/%d/copy", id), nil, map[string]any{"target_folder_id": targetFolderID}, nil)
}

func fileSize(p string) int64 {
	if st, err := os.Stat(p); err == nil {
		return st.Size()
	}
	return 0
}
