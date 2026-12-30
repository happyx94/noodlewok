package noodlewok

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Client talks to one ComfyUI server. It is safe for concurrent use.
type Client struct {
	baseURL  *url.URL
	clientID string
	header   http.Header
	hc       *http.Client

	// targeted caches whether the server honors prompt_id on /interrupt: 0 unknown, 1 yes, 2 no.
	targetedMu sync.Mutex
	targeted   int

	// routes caches which paths the server answers on: routesUnknown, routesAPI or routesLegacy.
	routes atomic.Int32

	// jobsCancel caches whether the server has the jobs cancel call: cancelUnknown, cancelJobsAPI or
	// cancelLegacy.
	jobsCancel atomic.Int32
}

const (
	routesUnknown int32 = iota
	// routesAPI: the server answers under /api (every tagged ComfyUI release does).
	routesAPI
	// routesLegacy: only the old unprefixed paths work (servers from before mid 2024, or a proxy that only
	// forwards those).
	routesLegacy
)

// Option configures a [Client].
type Option func(*Client)

// WithHeader adds a header sent with every request, including the websocket upgrade. Use it for a reverse proxy
// that needs auth. These headers are dropped when a redirect goes to another scheme, host or port.
func WithHeader(key, value string) Option {
	return func(c *Client) { c.header.Add(key, value) }
}

// WithHTTPClient sets the HTTP client. The client is copied, and its CheckRedirect is wrapped so headers from
// [WithHeader] (and Authorization, Proxy-Authorization and Cookie) are dropped on cross-origin redirects. Don't
// set a Timeout on it if you use websockets for long runs; use contexts instead.
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) { c.hc = hc }
}

// WithClientID sets the websocket client id. The default is a new random UUID.
func WithClientID(id string) Option {
	return func(c *Client) { c.clientID = id }
}

// New makes a client for the server at baseURL, for example http://127.0.0.1:8188. A path prefix such as
// https://example.com/comfy works for servers behind a reverse proxy. The URL must be http or https, without a
// query, fragment or user info.
func New(baseURL string, opts ...Option) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		// url.Parse errors quote the raw input, which may hold a password.
		return nil, errors.New("noodlewok: invalid base URL")
	}
	scheme := strings.ToLower(u.Scheme)
	// The URL isn't repeated in these errors: Redacted only masks a password in user info, not one in a URL
	// without a scheme ("user:pass@host" parses with "user" as the scheme) or a token in the query.
	switch {
	case scheme != "http" && scheme != "https", u.Host == "", u.Opaque != "":
		return nil, errors.New("noodlewok: invalid base URL: not an http or https URL")
	case u.User != nil:
		return nil, errors.New("noodlewok: invalid base URL: put credentials in a header with WithHeader, not in the URL")
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, errors.New("noodlewok: invalid base URL: must not have a query or fragment")
	}
	u.Scheme = scheme
	c := &Client{baseURL: u, header: http.Header{}}
	for _, o := range opts {
		o(c)
	}
	if c.clientID == "" {
		c.clientID = newUUID()
	}
	base := c.hc
	if base == nil {
		base = &http.Client{}
	}
	hc := *base
	hc.CheckRedirect = stripOnCrossOrigin(base.CheckRedirect, c.header)
	c.hc = &hc
	return c, nil
}

// ClientID is the websocket client id. Prompts queued by this client carry it, so the server sends their
// progress to this client's [Client.Events] socket.
func (c *Client) ClientID() string { return c.clientID }

// BaseURL returns a copy of the server root.
func (c *Client) BaseURL() *url.URL { u := *c.baseURL; return &u }

// --- Prompts and queue ---

// QueueOptions tune [Client.QueuePrompt].
type QueueOptions struct {
	// PromptID to use instead of a server-made one. Recent servers require a lowercase UUID.
	PromptID string
	// Front puts the prompt at the front of the queue.
	Front bool
	// ExtraData adds fields to extra_data, for example extra_pnginfo.
	ExtraData map[string]any
	// PartialExecutionTargets only runs these output nodes (supported by recent servers).
	PartialExecutionTargets []string
}

// QueuePrompt queues a workflow and returns as soon as the server accepted it. Use [Client.Run] to also wait
// for the result. It returns a *[PromptRejected] if the server refused the workflow.
func (c *Client) QueuePrompt(ctx context.Context, w Workflow, opts *QueueOptions) (*QueuedPrompt, error) {
	return c.queuePrompt(ctx, w, opts, c.clientID)
}

func (c *Client) queuePrompt(ctx context.Context, w Workflow, opts *QueueOptions, socketID string) (*QueuedPrompt, error) {
	if opts == nil {
		opts = &QueueOptions{}
	}
	body := map[string]any{"prompt": w, "client_id": socketID}
	if opts.PromptID != "" {
		body["prompt_id"] = opts.PromptID
	}
	if opts.Front {
		body["front"] = true
	}
	if opts.ExtraData != nil {
		body["extra_data"] = opts.ExtraData
	}
	if opts.PartialExecutionTargets != nil {
		body["partial_execution_targets"] = opts.PartialExecutionTargets
	}
	data, err := c.do(ctx, http.MethodPost, []string{"prompt"}, nil, body, promptError)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/prompt response is not an object")
	}
	id, ok := strOK(o["prompt_id"])
	if !ok {
		return nil, unexpected("/prompt response has no prompt_id")
	}
	return &QueuedPrompt{PromptID: id, Number: int64(float(o["number"])), NodeErrors: obj(o["node_errors"])}, nil
}

// Queue returns the running and pending items.
func (c *Client) Queue(ctx context.Context) (*QueueState, error) {
	data, err := c.do(ctx, http.MethodGet, []string{"queue"}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/queue response is not a JSON object")
	}
	return &QueueState{Running: queueItems(o["queue_running"]), Pending: queueItems(o["queue_pending"])}, nil
}

// DeleteFromQueue removes pending prompts. Running prompts are not touched; see [Client.Interrupt].
func (c *Client) DeleteFromQueue(ctx context.Context, promptIDs ...string) error {
	_, err := c.do(ctx, http.MethodPost, []string{"queue"}, nil, map[string]any{"delete": nonNil(promptIDs)}, nil)
	return err
}

// ClearQueue removes every pending prompt.
func (c *Client) ClearQueue(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodPost, []string{"queue"}, nil, map[string]any{"clear": true}, nil)
	return err
}

// Interrupt stops the running prompt. With a promptID, recent servers only stop it if that prompt is the one
// running; older servers stop whatever runs. Pass "" to stop whatever runs.
func (c *Client) Interrupt(ctx context.Context, promptID string) error {
	body := map[string]any{}
	if promptID != "" {
		body["prompt_id"] = promptID
	}
	_, err := c.do(ctx, http.MethodPost, []string{"interrupt"}, nil, body, nil)
	return err
}

// --- History and outputs ---

// History returns history entries, oldest first, in the order the server keeps them. maxItems <= 0 means no
// limit. With maxItems > 0 and offset 0 you get the newest maxItems entries; a positive offset counts from the
// oldest entry instead, which is how the server pages.
func (c *Client) History(ctx context.Context, maxItems, offset int) ([]HistoryEntry, error) {
	q := url.Values{}
	if maxItems > 0 {
		q.Set("max_items", strconv.Itoa(maxItems))
	}
	if offset > 0 {
		q.Set("offset", strconv.Itoa(offset))
	}
	data, err := c.do(ctx, http.MethodGet, []string{"history"}, q, nil, nil)
	if err != nil {
		return nil, err
	}
	list, ok := historyList(data)
	if !ok {
		return nil, unexpected("/history response is not a JSON object")
	}
	return list, nil
}

// HistoryFor returns the history entry for one prompt, or nil if the server has none (still queued, running,
// or unknown).
func (c *Client) HistoryFor(ctx context.Context, promptID string) (*HistoryEntry, error) {
	data, err := c.do(ctx, http.MethodGet, []string{"history", promptID}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	all := obj(data)
	if all == nil {
		return nil, unexpected("/history response is not a JSON object")
	}
	raw, ok := all[promptID]
	if !ok {
		return nil, nil
	}
	o := obj(raw)
	if o == nil {
		return nil, nil
	}
	return &HistoryEntry{PromptID: promptID, Raw: o}, nil
}

// DeleteHistory removes entries from history.
func (c *Client) DeleteHistory(ctx context.Context, promptIDs ...string) error {
	_, err := c.do(ctx, http.MethodPost, []string{"history"}, nil, map[string]any{"delete": nonNil(promptIDs)}, nil)
	return err
}

// ClearHistory removes all history.
func (c *Client) ClearHistory(ctx context.Context) error {
	_, err := c.do(ctx, http.MethodPost, []string{"history"}, nil, map[string]any{"clear": true}, nil)
	return err
}

// View downloads a file into memory. Use [Client.Download] for large files such as videos.
func (c *Client) View(ctx context.Context, f FileRef) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := c.Download(ctx, f, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Download streams a file to w and returns the number of bytes written.
func (c *Client) Download(ctx context.Context, f FileRef, w io.Writer) (int64, error) {
	q := viewQuery(f)
	resp, err := c.send(ctx, func(legacy bool) (*http.Request, error) {
		return c.newRequest(ctx, http.MethodGet, c.apiURL([]string{"view"}, q, legacy), nil)
	})
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return 0, httpError(resp.StatusCode, body)
	}
	return io.Copy(w, resp.Body)
}

// ViewURL is the /api/view URL for a file, or /view once the client has found an old server, for handing to an image loader. It doesn't carry the headers set with
// [WithHeader].
func (c *Client) ViewURL(f FileRef) string { return c.viewURL(f).String() }

func (c *Client) viewURL(f FileRef) *url.URL {
	return c.apiURL([]string{"view"}, viewQuery(f), c.routes.Load() == routesLegacy)
}

func viewQuery(f FileRef) url.Values {
	q := url.Values{}
	q.Set("filename", f.Filename)
	q.Set("subfolder", f.Subfolder)
	t := f.Type
	if t == "" {
		t = FolderOutput
	}
	q.Set("type", t)
	return q
}

// --- Uploads ---

// UploadOptions tune [Client.UploadImage] and [Client.UploadMask].
type UploadOptions struct {
	Subfolder string
	// Type is the server folder; [FolderInput] when empty.
	Type string
	// Overwrite replaces a file with the same name instead of letting the server pick a new name.
	Overwrite bool
}

// UploadImage uploads an image for a LoadImage node. It returns the name the server stored it under, which can
// differ from filename when a file with that name exists and Overwrite is false. The image is read into memory.
func (c *Client) UploadImage(ctx context.Context, image io.Reader, filename string, opts *UploadOptions) (FileRef, error) {
	return c.upload(ctx, []string{"upload", "image"}, image, filename, mimeType(filename), opts, nil)
}

// UploadMask uploads a mask and applies it to the alpha channel of original, an image already on the server. If
// that image doesn't exist the server still answers 200 but writes nothing.
func (c *Client) UploadMask(ctx context.Context, mask io.Reader, filename string, original FileRef, opts *UploadOptions) (FileRef, error) {
	t := original.Type
	if t == "" {
		t = FolderInput
	}
	ref, _ := json.Marshal(map[string]string{"filename": original.Filename, "subfolder": original.Subfolder, "type": t})
	return c.upload(ctx, []string{"upload", "mask"}, mask, filename, "image/png", opts, map[string]string{"original_ref": string(ref)})
}

func (c *Client) upload(ctx context.Context, p []string, r io.Reader, filename, mime string, opts *UploadOptions, extra map[string]string) (FileRef, error) {
	if opts == nil {
		opts = &UploadOptions{}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="%s"`, quoteField(filename)))
	h.Set("Content-Type", mime)
	part, err := mw.CreatePart(h)
	if err != nil {
		return FileRef{}, err
	}
	if _, err := io.Copy(part, r); err != nil {
		return FileRef{}, err
	}
	t := opts.Type
	if t == "" {
		t = FolderInput
	}
	fields := [][2]string{{"type", t}, {"subfolder", opts.Subfolder}, {"overwrite", strconv.FormatBool(opts.Overwrite)}}
	for k, v := range extra {
		fields = append(fields, [2]string{k, v})
	}
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return FileRef{}, err
		}
	}
	if err := mw.Close(); err != nil {
		return FileRef{}, err
	}
	resp, err := c.send(ctx, func(legacy bool) (*http.Request, error) {
		req, err := c.newRequest(ctx, http.MethodPost, c.apiURL(p, nil, legacy), bytes.NewReader(buf.Bytes()))
		if err == nil {
			req.Header.Set("Content-Type", mw.FormDataContentType())
		}
		return req, err
	})
	if err != nil {
		return FileRef{}, err
	}
	data, err := readBody(resp, nil)
	if err != nil {
		return FileRef{}, err
	}
	f, ok := fileRefFrom(obj(data), t)
	if !ok {
		return FileRef{}, unexpected("upload response has no file name")
	}
	return f, nil
}

// --- Server info ---

// ObjectInfo returns every node class the server knows, with inputs and outputs. Large on servers with many
// custom nodes.
func (c *Client) ObjectInfo(ctx context.Context) (map[string]json.RawMessage, error) {
	data, err := c.do(ctx, http.MethodGet, []string{"object_info"}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/object_info response is not an object")
	}
	return o, nil
}

// ObjectInfoFor returns one node class, or nil if the server doesn't have it.
func (c *Client) ObjectInfoFor(ctx context.Context, nodeClass string) (json.RawMessage, error) {
	data, err := c.do(ctx, http.MethodGet, []string{"object_info", nodeClass}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	all := obj(data)
	if all == nil {
		return nil, unexpected("/object_info response is not a JSON object")
	}
	v, ok := all[nodeClass]
	if !ok {
		return nil, nil
	}
	return v, nil
}

// SystemStats returns versions and devices.
func (c *Client) SystemStats(ctx context.Context) (*SystemStats, error) {
	data, err := c.do(ctx, http.MethodGet, []string{"system_stats"}, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/system_stats response is not an object")
	}
	return systemStatsFrom(o), nil
}

// ModelFolders lists model folder names, such as checkpoints and loras.
func (c *Client) ModelFolders(ctx context.Context) ([]string, error) {
	return c.stringList(ctx, []string{"models"})
}

// Models lists model file names in one folder.
func (c *Client) Models(ctx context.Context, folder string) ([]string, error) {
	return c.stringList(ctx, []string{"models", folder})
}

// ModelMetadata returns the __metadata__ block of a .safetensors model file, such as the training details stored
// in a LoRA. filename may include a subfolder, like "sdxl/style.safetensors". Values are normally strings; any
// other value is returned as JSON text, as the server encoded it. The server answers 404, as an *HTTPError, for a
// missing file, a name that doesn't end in .safetensors, or a file without metadata.
func (c *Client) ModelMetadata(ctx context.Context, folder, filename string) (map[string]string, error) {
	q := url.Values{}
	q.Set("filename", filename)
	data, err := c.do(ctx, http.MethodGet, []string{"view_metadata", folder}, q, nil, nil)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/view_metadata response is not a JSON object")
	}
	out := make(map[string]string, len(o))
	for key, raw := range o {
		var value string
		if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &value) == nil {
			out[key] = value
		} else {
			out[key] = string(raw)
		}
	}
	return out, nil
}

// Embeddings lists embedding names.
func (c *Client) Embeddings(ctx context.Context) ([]string, error) {
	return c.stringList(ctx, []string{"embeddings"})
}

func (c *Client) stringList(ctx context.Context, p []string) ([]string, error) {
	data, err := c.do(ctx, http.MethodGet, p, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	var list []json.RawMessage
	if json.Unmarshal(data, &list) != nil || list == nil {
		return nil, unexpected("/" + strings.Join(p, "/") + " response is not a JSON array")
	}
	out := strs(data)
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// Free asks the server to unload models and/or free cached memory once it's idle.
func (c *Client) Free(ctx context.Context, unloadModels, freeMemory bool) error {
	_, err := c.do(ctx, http.MethodPost, []string{"free"}, nil, map[string]any{"unload_models": unloadModels, "free_memory": freeMemory}, nil)
	return err
}

// --- Plumbing ---

func (c *Client) url(segments []string, q url.Values) *url.URL {
	u := *c.baseURL
	p := strings.TrimRight(u.EscapedPath(), "/")
	for _, s := range segments {
		p += "/" + escapeSegment(s)
	}
	u.RawPath = p
	u.Path, _ = url.PathUnescape(p)
	u.RawQuery = ""
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return &u
}

// escapeSegment escapes one path segment. "." and ".." would be read as dot segments and climb out of a proxy
// prefix, so they are escaped too.
func escapeSegment(s string) string {
	if s == "." || s == ".." {
		return strings.Repeat("%2E", len(s))
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || ch == '-' || ch == '.' || ch == '_' || ch == '~' {
			b.WriteByte(ch)
		} else {
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

func (c *Client) newRequest(ctx context.Context, method string, u *url.URL, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	for k, vs := range c.header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	return req, nil
}

type errorFunc func(code int, body []byte) error

// apiURL is the URL of a core route. ComfyUI has served every route under /api since before its first tagged
// release (v0.0.1, August 2024), and v0.50.0 deprecates the unprefixed copies, so the prefix is used unless the
// server turned out to only know the old paths.
func (c *Client) apiURL(segments []string, q url.Values, legacy bool) *url.URL {
	if !legacy {
		segments = append([]string{"api"}, segments...)
	}
	return c.url(segments, q)
}

// do calls a core route, /api/<p> on current servers and /<p> on old ones (see [Client.send]).
func (c *Client) do(ctx context.Context, method string, p []string, q url.Values, body any, onError errorFunc) ([]byte, error) {
	return c.request(ctx, method, func(legacy bool) *url.URL { return c.apiURL(p, q, legacy) }, true, body, onError)
}

// doExact calls exactly path p, for routes that only exist under /api (the jobs API).
func (c *Client) doExact(ctx context.Context, method string, p []string, q url.Values, body any, onError errorFunc) ([]byte, error) {
	return c.request(ctx, method, func(bool) *url.URL { return c.url(p, q) }, false, body, onError)
}

func (c *Client) request(ctx context.Context, method string, u func(legacy bool) *url.URL, fallback bool, body any, onError errorFunc) ([]byte, error) {
	var enc []byte
	if body != nil {
		var err error
		if enc, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	build := func(legacy bool) (*http.Request, error) {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(enc)
		}
		req, err := c.newRequest(ctx, method, u(legacy), r)
		if err == nil && body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, err
	}
	var resp *http.Response
	var err error
	if fallback {
		resp, err = c.send(ctx, build)
	} else {
		var req *http.Request
		if req, err = build(false); err == nil {
			resp, err = c.hc.Do(req)
		}
	}
	if err != nil {
		return nil, err
	}
	return readBody(resp, onError)
}

// send runs a request to a core route; build makes it for the old unprefixed paths when legacy is true. A 404
// from an /api path, while the client doesn't know yet which paths the server uses, makes it check with
// /system_stats. On a server that only answers the old paths the request is sent again without the prefix, and
// the answer is kept for later calls.
func (c *Client) send(ctx context.Context, build func(legacy bool) (*http.Request, error)) (*http.Response, error) {
	legacy := c.routes.Load() == routesLegacy
	req, err := build(legacy)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil || legacy {
		return resp, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		c.routes.CompareAndSwap(routesUnknown, routesAPI)
		return resp, nil
	}
	if resp.StatusCode != http.StatusNotFound || c.routes.Load() == routesAPI {
		return resp, nil
	}
	// Finish with this response before asking anything else, so a client limited to one connection per host
	// doesn't wait on itself.
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(body))
	// Another call may have found an old server while this one was out.
	if c.routes.Load() != routesLegacy && !c.legacyOnly(ctx) {
		return resp, nil
	}
	if req, err = build(true); err != nil {
		return nil, err
	}
	return c.hc.Do(req)
}

// legacyOnly reports whether the server answers /system_stats but not /api/system_stats. A clear answer either
// way is cached; anything else (an error, a 401 from a proxy, a 200 that isn't JSON or a body that couldn't be
// read) leaves the question open for the next 404.
func (c *Client) legacyOnly(ctx context.Context) bool {
	probe := func(legacy bool) int {
		req, err := c.newRequest(ctx, http.MethodGet, c.apiURL([]string{"system_stats"}, nil, legacy), nil)
		if err != nil {
			return 0
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return 0
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 200 && resp.StatusCode <= 299 && (err != nil || obj(data) == nil) {
			return 0 // a 200 that isn't the stats object, such as a proxy login page
		}
		return resp.StatusCode
	}
	switch code := probe(false); {
	case code >= 200 && code <= 299:
		c.routes.CompareAndSwap(routesUnknown, routesAPI)
		return false
	case code != http.StatusNotFound:
		return false
	}
	if code := probe(true); code >= 200 && code <= 299 {
		c.routes.CompareAndSwap(routesUnknown, routesLegacy)
		return c.routes.Load() == routesLegacy
	}
	return false
}

// readBody returns a response's body and closes it; non-2xx responses become errors.
func readBody(resp *http.Response, onError errorFunc) ([]byte, error) {
	if onError == nil {
		onError = httpError
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, onError(resp.StatusCode, body)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	// Check JSON whatever the Content-Type says: a proxy login page served with 200 must not read as an empty
	// queue or missing history.
	if len(bytes.TrimSpace(data)) > 0 && !json.Valid(data) {
		return nil, unexpected("server sent a response that is not JSON")
	}
	return data, nil
}

// stripOnCrossOrigin wraps CheckRedirect so headers we add, plus Authorization, Proxy-Authorization and Cookie,
// never reach another scheme, host or port. Go's own redirect handling keeps custom headers and only compares
// host names.
func stripOnCrossOrigin(next func(*http.Request, []*http.Request) error, added http.Header) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 && !sameOrigin(via[0].URL, req.URL) {
			for k := range added {
				req.Header.Del(k)
			}
			for _, k := range []string{"Authorization", "Proxy-Authorization", "Cookie"} {
				req.Header.Del(k)
			}
		}
		if next != nil {
			return next(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func port(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return "443"
	default:
		return "80"
	}
}

// quoteField escapes a value for a quoted multipart header parameter the way mime/multipart does. Line breaks
// would end the header early, so they are dropped.
func quoteField(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "").Replace(s)
}

func mimeType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return "application/octet-stream"
	}
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand doesn't fail on supported platforms; fall back to the clock rather than panic.
		t := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(t >> (8 * (i % 8)))
		}
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
