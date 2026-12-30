package noodlewok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// --- User data and settings ---

// UserFile is a file in the user data folder: user/default on the server, or the user's own folder when the
// server runs with --multi-user.
type UserFile struct {
	// Path is relative to the user data folder and uses "/" between folders, so it can be passed straight to
	// [Client.ReadUserFile] and the other calls.
	Path     string
	Size     int64
	Modified time.Time
	// Created is the file's ctime as the server reports it: creation time on Windows, the last metadata change on
	// Linux and macOS.
	Created time.Time
}

// UserFilesOptions tune [Client.UserFiles].
type UserFilesOptions struct {
	// Recurse also lists files in subfolders.
	Recurse bool
}

// UserFileOptions tune [Client.WriteUserFile] and [Client.MoveUserFile].
type UserFileOptions struct {
	// Overwrite replaces a file that's already there. Without it, a file or folder already at the path makes the
	// call fail with an error matching [ErrUserFileExists].
	Overwrite bool
}

// ErrUserFileNotFound means the user data file or folder doesn't exist. The error also wraps the *[HTTPError]
// the server sent. A 404 from a proxy that doesn't forward these paths can't be told apart from a missing file,
// so it matches too.
var ErrUserFileNotFound = errors.New("noodlewok: user data file not found")

// ErrUserFileExists means a file or folder already exists at the target path and Overwrite wasn't set. The error also wraps the
// *[HTTPError] the server sent.
var ErrUserFileExists = errors.New("noodlewok: user data file already exists")

// ErrInvalidUserPath means a path was empty, started with "/", or was "." or ".." on its own ([Client.UserFiles]
// takes "."). Paths are relative to the user data folder.
var ErrInvalidUserPath = errors.New("noodlewok: invalid user data path")

// ErrInvalidSettingID means the setting id was empty.
var ErrInvalidSettingID = errors.New("noodlewok: empty setting id")

func badUserPath(p string) bool {
	return p == "" || p == "." || p == ".." || strings.HasPrefix(p, "/")
}

type userFileError struct {
	kind error
	http *HTTPError
}

func (e *userFileError) Error() string { return e.kind.Error() + " (" + e.http.Message + ")" }

func (e *userFileError) Unwrap() []error { return []error{e.kind, e.http} }

func userError(code int, body []byte) error { return userErrorStatus(code, "", body) }

// userErrorStatus is userError with the response's status line, used when the body is empty: ComfyUI puts some
// messages, such as "Invalid filename", only in the reason phrase.
func userErrorStatus(code int, status string, body []byte) error {
	err := &HTTPError{}
	if e, ok := httpError(code, body).(*HTTPError); ok {
		err = e
	}
	if err.Message == "HTTP "+strconv.Itoa(code) {
		// The user data routes answer with plain text such as "File already exists".
		if msg := clip(bytes.TrimSpace(body)); msg != "" && len(msg) <= 200 && obj(body) == nil {
			err.Message += ": " + msg
		} else if msg == "" {
			reason := strings.TrimSpace(strings.TrimPrefix(status, strconv.Itoa(code)))
			if reason != "" && reason != http.StatusText(code) {
				err.Message += ": " + reason
			}
		}
	}
	switch code {
	case http.StatusNotFound:
		return &userFileError{ErrUserFileNotFound, err}
	case http.StatusConflict:
		return &userFileError{ErrUserFileExists, err}
	}
	return err
}

// UserFiles lists the files in dir, a folder inside the user data folder such as "workflows". Each Path includes
// dir, so it can be read back as is. A folder that doesn't exist gives an error matching [ErrUserFileNotFound];
// ComfyUI creates "workflows" when the first workflow is saved. Pass "." to list the top of the user data folder.
func (c *Client) UserFiles(ctx context.Context, dir string, opts *UserFilesOptions) ([]UserFile, error) {
	if dir != "." && badUserPath(dir) {
		return nil, ErrInvalidUserPath
	}
	q := url.Values{}
	q.Set("dir", dir)
	q.Set("full_info", "true")
	if opts != nil && opts.Recurse {
		q.Set("recurse", "true")
	}
	resp, err := c.userSend(ctx, http.MethodGet, []string{"userdata"}, q, nil)
	if err != nil {
		return nil, err
	}
	data, err := readUserBody(resp)
	if err != nil {
		return nil, err
	}
	base := path.Clean(dir)
	var list []json.RawMessage
	if json.Unmarshal(data, &list) != nil || list == nil {
		return nil, unexpected("/userdata response is not a JSON array")
	}
	out := make([]UserFile, 0, len(list))
	for _, raw := range list {
		f, ok := userFileFrom(obj(raw))
		if !ok {
			return nil, unexpected("/userdata entry has no path")
		}
		f.Path = path.Join(base, f.Path)
		out = append(out, f)
	}
	return out, nil
}

// ReadUserFile returns the contents of a user data file, for example "workflows/portrait.json" or
// "comfy.templates.json". A missing file gives an error matching [ErrUserFileNotFound]. Like [Client.Download],
// any 2xx body comes back as is, so a proxy's login page would read as the file.
func (c *Client) ReadUserFile(ctx context.Context, path string) ([]byte, error) {
	if badUserPath(path) {
		return nil, ErrInvalidUserPath
	}
	resp, err := c.userSend(ctx, http.MethodGet, []string{"userdata", path}, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, userErrorStatus(resp.StatusCode, resp.Status, body)
	}
	return io.ReadAll(resp.Body)
}

// WriteUserFile saves data as a user data file, creating its folders as needed. Workflows the ComfyUI web app
// lists in its sidebar live under "workflows/". An existing file is only replaced with opts.Overwrite.
func (c *Client) WriteUserFile(ctx context.Context, path string, data []byte, opts *UserFileOptions) (*UserFile, error) {
	if badUserPath(path) {
		return nil, ErrInvalidUserPath
	}
	if data == nil {
		data = []byte{}
	}
	return c.userFileCall(ctx, []string{"userdata", path}, data, opts)
}

// MoveUserFile moves or renames a user data file, creating the target's folders as needed. An existing file or
// folder at to gives an error matching [ErrUserFileExists] unless opts.Overwrite is set. With Overwrite, if to is an
// existing folder the server moves the file into it and the returned UserFile describes the folder (its Size is not
// meaningful). A missing
// source gives an error matching [ErrUserFileNotFound].
func (c *Client) MoveUserFile(ctx context.Context, from, to string, opts *UserFileOptions) (*UserFile, error) {
	if badUserPath(from) || badUserPath(to) {
		return nil, ErrInvalidUserPath
	}
	return c.userFileCall(ctx, []string{"userdata", from, "move", to}, nil, opts)
}

// DeleteUserFile deletes a user data file. A missing file gives an error matching [ErrUserFileNotFound].
func (c *Client) DeleteUserFile(ctx context.Context, path string) error {
	if badUserPath(path) {
		return ErrInvalidUserPath
	}
	resp, err := c.userSend(ctx, http.MethodDelete, []string{"userdata", path}, nil, nil)
	if err != nil {
		return err
	}
	_, err = readUserBody(resp)
	return err
}

// readUserBody is readBody with the user data error mapping, keeping the reason phrase when the body is empty.
func readUserBody(resp *http.Response) ([]byte, error) {
	return readBody(resp, func(code int, body []byte) error { return userErrorStatus(code, resp.Status, body) })
}

func (c *Client) userFileCall(ctx context.Context, p []string, data []byte, opts *UserFileOptions) (*UserFile, error) {
	q := url.Values{}
	q.Set("full_info", "true")
	if opts == nil || !opts.Overwrite {
		q.Set("overwrite", "false")
	}
	resp, err := c.userSend(ctx, http.MethodPost, p, q, data)
	if err != nil {
		return nil, err
	}
	body, err := readUserBody(resp)
	if err != nil {
		return nil, err
	}
	f, ok := userFileFrom(obj(body))
	if !ok {
		return nil, unexpected("/userdata response has no path")
	}
	return &f, nil
}

// userSend sends a raw body (or none, when data is nil) to a core route. The path segments are escaped one by
// one, so a "/" inside a user data path is sent as %2F, the way the ComfyUI web app sends it.
func (c *Client) userSend(ctx context.Context, method string, p []string, q url.Values, data []byte) (*http.Response, error) {
	return c.send(ctx, func(legacy bool) (*http.Request, error) {
		var r io.Reader
		if data != nil {
			r = bytes.NewReader(data)
		}
		req, err := c.newRequest(ctx, method, c.apiURL(p, q, legacy), r)
		if err == nil && data != nil {
			req.Header.Set("Content-Type", "application/octet-stream")
		}
		return req, err
	})
}

func userFileFrom(o map[string]json.RawMessage) (UserFile, bool) {
	p, ok := strOK(o["path"])
	if !ok || p == "" {
		return UserFile{}, false
	}
	return UserFile{
		Path:     p,
		Size:     int64(float(o["size"])),
		Modified: millis(float(o["modified"])),
		Created:  millis(float(o["created"])),
	}, true
}

// millis turns a Unix time in milliseconds into a time.Time; 0 or a value out of range gives the zero time.
func millis(ms float64) time.Time {
	if ms <= 0 || math.IsNaN(ms) || ms > 1e15 {
		return time.Time{}
	}
	return time.UnixMilli(int64(ms))
}

// Settings returns the user's ComfyUI settings (comfy.settings.json), keyed by setting id such as
// "Comfy.ColorPalette". A user with no saved settings gets an empty map.
func (c *Client) Settings(ctx context.Context) (map[string]json.RawMessage, error) {
	data, err := c.do(ctx, http.MethodGet, []string{"settings"}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/settings response is not an object")
	}
	return o, nil
}

// Setting returns one setting, or nil if it isn't set or is set to null. The API has no call to remove a
// setting.
func (c *Client) Setting(ctx context.Context, id string) (json.RawMessage, error) {
	if id == "" {
		return nil, ErrInvalidSettingID
	}
	data, err := c.do(ctx, http.MethodGet, []string{"settings", id}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	v := json.RawMessage(bytes.TrimSpace(data))
	if len(v) == 0 || string(v) == "null" {
		return nil, nil
	}
	return v, nil
}

// SetSetting saves one setting. value is encoded as JSON. The server reads, changes and writes the whole
// settings file without a lock, so two calls at the same time can lose one of the changes.
func (c *Client) SetSetting(ctx context.Context, id string, value any) error {
	if id == "" {
		return ErrInvalidSettingID
	}
	enc, err := json.Marshal(value)
	if err != nil {
		return err
	}
	_, err = c.do(ctx, http.MethodPost, []string{"settings", id}, nil, json.RawMessage(enc), nil)
	return err
}

// SetSettings saves several settings at once. Settings not in values keep their saved value.
func (c *Client) SetSettings(ctx context.Context, values map[string]any) error {
	if values == nil {
		values = map[string]any{}
	}
	_, err := c.do(ctx, http.MethodPost, []string{"settings"}, nil, values, nil)
	return err
}
