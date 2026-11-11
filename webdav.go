package main;

import (
	"fmt"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/xml"
	"errors"
	"io"
	"io/ioutil"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"bazil.org/fuse"
)

type davEmpty struct {}
type davSem chan davEmpty

type DavClient struct {
	Url		string
	Username	string
	Password	string
	Cookie		string
	Methods		map[string]bool
	DavSupport	map[string]bool
	IsSabre		bool
	IsApache	bool
	PutDisabled	bool
	MaxConns	int
	MaxIdleConns	int
	TLSSkipVerify	bool
	// HTTP2 lets the transport use HTTP/2 when the server offers it. Off by
	// default: with h2, maxconns no longer counts TCP connections.
	HTTP2		bool
	// Retries is how many extra attempts a read-only request gets after
	// the connection was dropped under it; 0 turns retrying off.
	Retries		int
	RetryDelay	time.Duration
	IdleTimeout	time.Duration
	Timeout		time.Duration
	base		string
	cc		*http.Client
	davSem		davSem
}

type DavError struct {
	Code		int
	Message		string
	Location	string
	Errnum		syscall.Errno
}

type Dnode struct {
	Name		string
	Target		string
	IsDir		bool
	IsLink		bool
	Mtime		time.Time
	Ctime		time.Time
	Size		uint64
	// ETag is the strong entity tag as the server sent it (with its
	// quotes), or "" if there is none or it is weak. Ranges of one file
	// are only combined when the tag is the same: see GetRangeIf.
	ETag		string
}

type Props struct {
	Name		string		`xml:"-"`
	ResourceType_	ResourceType	`xml:"resourcetype"`
	RefTarget_	RefTarget	`xml:"reftarget"`
	ResourceType	string		`xml:"-"`
	RefTarget	string		`xml:"-"`
	CreationDate	string		`xml:"creationdate"`
	LastModified	string		`xml:"getlastmodified"`
	Etag		string		`xml:"getetag"`
	ContentLength	string		`xml:"getcontentlength"`
	SpaceUsed	string		`xml:"quota-used-bytes"`
	SpaceFree	string		`xml:"quota-available-bytes"`
}

type ResourceType struct {
	Collection	*struct{}	`xml:"collection"`
	RedirectRef	*struct{}	`xml:"redirectref"`
}

type RefTarget struct {
	Href		*string		`xml:"href"`
}

type Propstat struct {
	Props		*Props		`xml:"prop"`
}

type Response struct {
	Href		string		`xml:"href"`
	Propstat	*Propstat	`xml:"propstat"`
}

type MultiStatus struct {
	Responses	[]Response	`xml:"response"`
}

var mostProps = "<D:resourcetype/><D:creationdate/><D:getlastmodified/><D:getetag/><D:getcontentlength/>"

var davTimeFormat = "2006-01-02T15:04:05Z"

var davToErrnoMap = map[int]syscall.Errno{
	403:	syscall.EACCES,
	404:	syscall.ENOENT,
	405:	syscall.EACCES,
	408:	syscall.ETIMEDOUT,
	409:	syscall.ENOENT,
	412:	syscall.ESTALE,
	416:	syscall.ERANGE,
	504:	syscall.ETIMEDOUT,
}

var userAgent string

func init() {
	userAgent = fmt.Sprintf("fuse-webdavfs/%s%s (Go) %s (%s)", VERSION, buildInfo, runtime.GOOS, runtime.GOARCH)
}

func davToErrno(err *DavError) (*DavError) {
	if fe, ok := davToErrnoMap[err.Code]; ok {
		err.Errnum = fe
		return err
	}
	err.Errnum = syscall.EIO
	return err
}

// Defaults for the retry and timeout mount options.
const (
	defaultRetries     = 3
	defaultRetryDelay  = 100 * time.Millisecond
	defaultIdleTimeout = 45 * time.Second
	defaultTimeout     = 60 * time.Second

	// Hard limits. maxRetries and maxRetryDelay also bound the mount
	// options; the body limits protect against a server that sends far
	// more than was asked for.
	maxRetries      = 10
	maxRetryDelay   = 30 * time.Second
	maxPropFindBody = 16 << 20 // a 7000 entry listing is about 3 MB
	// No WebDAV answer nests deeper than about ten levels.
	maxPropFindDepth = 32
	depthCheckMinBody = 256 << 10
	// Parsing costs 25 to 70 times the body size in memory.
	maxPropFindParses = 4
	maxGetBody      = 64 << 20
	dialTimeout     = 10 * time.Second
	errorBodyDrain  = 4096
)

// propfindParses bounds how many PROPFIND answers are held and parsed at the
// same time: a hostile server could otherwise make a burst of directory
// listings cost gigabytes (encoding/xml allocates many times the body size).
var propfindParses = make(chan struct{}, maxPropFindParses)

// checkXMLDepth refuses documents that nest deeper than maxPropFindDepth,
// before the expensive struct decoding. RawToken does the tokenising (quotes,
// comments and CDATA included), so the count cannot be fooled by markup tricks,
// and it stops at the first level that is too deep.
func checkXMLDepth(b []byte) error {
	dec := xml.NewDecoder(bytes.NewReader(b))
	depth := 0
	for {
		tok, err := dec.RawToken()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
			if depth > maxPropFindDepth {
				return errors.New("PROPFIND answer nests too deeply")
			}
		case xml.EndElement:
			depth--
		}
	}
}

// readMultiStatus reads (size-limited) and parses a PROPFIND answer.
func readMultiStatus(ctx context.Context, body io.Reader) (obj MultiStatus, err error) {
	select {
	case propfindParses <- struct{}{}:
		defer func() { <-propfindParses }()
	case <-ctx.Done():
		err = ctx.Err()
		return
	}
	contents, err := ioutil.ReadAll(io.LimitReader(body, maxPropFindBody+1))
	if err != nil {
		return
	}
	if len(contents) > maxPropFindBody {
		err = errors.New("PROPFIND answer too large")
		return
	}
	// A small answer cannot be a memory bomb (the blow-up is a fixed factor of
	// the body size), and tokenising costs about as much as the parse itself,
	// so the check is only worth it for large bodies.
	if len(contents) > depthCheckMinBody {
		if err = checkXMLDepth(contents); err != nil {
			return
		}
	}
	err = xml.Unmarshal(contents, &obj)
	return
}

// validEntryName tells whether a name the server sent for a directory entry
// can be used as a file name here. "." stands for the directory itself and is
// handled by the caller. A hostile or broken server can send ".." (which
// getPath would then follow out of the directory), names with control
// characters (which break line based tools and logs) or names longer than
// NAME_MAX (which the kernel refuses anyway).
func validEntryName(name string) bool {
	if name == ".." || len(name) > 255 {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// strongETag returns the entity tag if it can be used with If-Match.
func strongETag(s string) string {
	s = strings.TrimSpace(s)
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return ""
	}
	return s
}

// quoteETag turns the getetag property into the form the ETag and If-Match
// headers use. Some servers (webdav-server-rs, for one) send the bare value
// in the property but the quoted one in the header; the bare value is not a
// valid entity tag, so strongETag would refuse it and no If-Match would ever
// be sent. Weak tags (W/"...") are left alone: strongETag refuses those on
// purpose.
func quoteETag(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || s[0] == '"' || strings.HasPrefix(s, "W/") {
		return s
	}
	if strings.ContainsAny(s, "\"\r\n") {
		return s // not a plain token; strongETag will refuse it
	}
	return `"` + s + `"`
}

// retryableMethod: only requests that can safely be sent twice. A write
// that died halfway may or may not have been applied, so those are never
// repeated here.
func retryableMethod(method string) bool {
	switch method {
	case "GET", "HEAD", "PROPFIND", "OPTIONS":
		return true
	}
	return false
}

// connectionDropped reports whether err means the server (or something on
// the path) closed the connection without a proper answer: an EOF before
// the response, a reset, or a broken pipe. These happen when an idle
// connection is reused just as the server drops it, or when the server
// drops a new connection under load, and a second try normally works.
// A refused connection (nothing listening) is not retried.
// Timeouts and cancelled contexts are not retried.
func connectionDropped(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	// net/http has no exported value for these.
	msg := err.Error()
	return strings.Contains(msg, "server closed idle connection") ||
		strings.Contains(msg, "GOAWAY") ||
		strings.Contains(msg, "connection reset by peer")
}

// retryWait sleeps before retry number attempt (1 for the first retry),
// doubling the delay each time up to maxRetryDelay. It returns false if ctx
// ended first.
func (d *DavClient) retryWait(ctx context.Context, attempt int) bool {
	delay := d.RetryDelay
	for i := 1; i < attempt && delay < maxRetryDelay; i++ {
		delay *= 2
	}
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}
	if delay <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func statusIsValid(resp *http.Response) bool {
	return resp.StatusCode / 100 == 2
}

func statusIsRedirect(resp *http.Response) bool {
	return resp.StatusCode / 100 == 3
}

func stripLastSlash(s string) string {
	l := len(s)
	for l > 0 {
		if s[l-1] != '/' {
			return s[:l]
		}
		l--
	}
	return s
}

func addSlash(s string) string {
	if len(s) > 0 && s[len(s)-1] != '/' {
		s += "/"
	}
	return s
}

func dirName(s string) string {
	s = stripLastSlash(s)
	i := strings.LastIndex(s, "/")
	if i > 0 {
		return s[:i]
	}
	return "/"
}

func parseTime (s string) (t time.Time) {
	if len(s) > 0 && s[0] >= '0' && s[0] <= '9' {
		t, _ = time.Parse(davTimeFormat, s)
	} else {
		t, _ = http.ParseTime(s)
	}
	return
}

func joinPath(s1, s2 string) string {
	if (len(s1) > 0 && s1[len(s1)-1] == '/') ||
	   (len(s2) > 0 && s2[0] == '/') {
		return s1 + s2
	}
	return s1 + "/" + s2
}

func stripHrefPrefix(href string, prefix string) (string, bool) {
	u, _ := url.ParseRequestURI(href)
	if u == nil {
		return "", false
	}
	name := u.Path
	if strings.HasPrefix(name, prefix) {
		name = name[len(prefix):]
	}
	i := strings.Index(name, "/")
	if i >= 0 && i < len(name) - 1 {
		return "", false
	}
	return name, true
}

func mapLine(s string) (m map[string]bool) {
	m = make(map[string]bool)
	elems := strings.Split(s, ",")
	for _, e := range elems {
		e = strings.TrimSpace(e)
		if e != "" {
			m[e] = true
		}
	}
	return
}

func getHeader(h http.Header, key string) string {
	key = http.CanonicalHeaderKey(key)
	return strings.Join(h[key], ",")
}

func drainBody(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	// Any error ends the loop: a truncated body gives ErrUnexpectedEOF
	// every time, never io.EOF.
	io.Copy(io.Discard, io.LimitReader(resp.Body, maxGetBody))
	resp.Body.Close()
	resp.Body = nil
}

func (d *DavError) Errno() fuse.Errno {
	return fuse.Errno(d.Errnum)
}

func (d *DavError) Error() string {
	return d.Message
}

// semAcquire blocks until a connection slot is free, or ctx is done -
// without this, a cancelled FUSE request would still hang here until a
// slot frees up even though the whole point of threading ctx through is
// that a cancelled request stops waiting immediately.
func (d *DavClient) semAcquire(ctx context.Context) error {
	if d.MaxConns > 0 {
		select {
		case d.davSem <- davEmpty{}:
		case <-ctx.Done():
			// Return a fuse.Errno (EINTR), not the raw ctx.Err() -
			// bazil.org/fuse only maps errors implementing its
			// ErrorNumber interface to a real errno; anything else
			// falls back to a generic EIO, which would make this
			// indistinguishable from an actual I/O failure.
			return EINTR
		}
	}
	return nil
}

func (d *DavClient) semRelease() {
	if d.MaxConns > 0 {
		<-d.davSem
	}
	return
}

func (d *DavClient) buildRequest(ctx context.Context, method string, path string, b ...interface{}) (req *http.Request, err error) {
	if len(path) == 0 || path[0] != '/' {
		err = errors.New("path does not start with /")
		return
	}
	var body io.Reader
	blen := 0
	if len(b) > 0 && b[0] != nil {
		switch v := b[0].(type) {
		case string:
			body = strings.NewReader(v)
			blen = len(v)
		case []byte:
			body = bytes.NewReader(v)
			blen = len(v)
		default:
			body = v.(io.Reader)
			blen = -1
		}
	}
	u := url.URL{ Path: path }
	req, err = http.NewRequestWithContext(ctx, method, d.Url + u.EscapedPath(), body)
	if err != nil {
		return
	}
	if (blen >= 0) {
		if blen == 0 {
			// Need this to FORCE the http client to send a
			// Content-Length header for size 0.
			req.TransferEncoding = []string{"identity"}
		}
		req.ContentLength = int64(blen)
	}
	if d.Username != "" || d.Password != "" {
		req.SetBasicAuth(d.Username, d.Password)
	}
	if d.Cookie != "" {
		req.Header.Set("Cookie", d.Cookie)
	}
	return
}

func (d *DavClient) request(ctx context.Context, method string, path string, b ...interface{}) (*http.Response, error) {
	req, err := d.buildRequest(ctx, method, path, b...)
	if err != nil {
		return nil, err
	}
	return d.do(req)
}

// do sends req, retrying a read-only request whose connection was dropped.
func (d *DavClient) do(req *http.Request) (*http.Response, error) {
	left := d.Retries
	return d.doRetry(req, &left)
}

// doRetry is do with a retry budget that the caller can share with its own
// retries (GetRange retries a body that broke off), so the two layers
// never multiply.
func (d *DavClient) doRetry(req *http.Request, left *int) (resp *http.Response, err error) {
	req.Header.Set("User-Agent", userAgent)

	if trace(T_HTTP_REQUEST) {
		tPrintf("%s %s HTTP/1.1", req.Method, req.URL.String())
		if trace(T_HTTP_HEADERS) {
			tPrintf("%s", tHeaders(req.Header, " "))
		}
		defer func() {
			if err != nil {
				tPrintf("%s request error: %v", req.Method, err)
			} else {
				tPrintf("%s %s", resp.Proto, resp.Status)
				if trace(T_HTTP_HEADERS) {
					tPrintf("%s", tHeaders(resp.Header, " "))
				}
			}
		}()
	}

	resp, err = d.cc.Do(req)
	for err != nil && *left > 0 &&
		retryableMethod(req.Method) && connectionDropped(err) &&
		req.Context().Err() == nil {
		attempt := d.Retries - *left + 1
		*left--
		statRetries.Add(1)
		if trace(T_HTTP_REQUEST) {
			tPrintf("%s %s: %v, retry %d of %d", req.Method, req.URL.String(), err, attempt, d.Retries)
		}
		if !d.retryWait(req.Context(), attempt) {
			break
		}
		if req.GetBody != nil {
			// A request body is consumed by the failed attempt.
			var body io.ReadCloser
			if body, err = req.GetBody(); err != nil {
				return
			}
			req.Body = body
		}
		resp, err = d.cc.Do(req)
	}
	if err != nil && *left == 0 && d.Retries > 0 && retryableMethod(req.Method) && connectionDropped(err) {
		statRetryGaveUp.Add(1)
	}
	if err != nil {
		// Always report this (not gated by -T) for methods that can
		// have side effects: if the request body had already been
		// sent when the context was cancelled, the server may have
		// applied the write before the client tore the connection
		// down, so "cancelled" here does not necessarily mean
		// "nothing changed on the remote". Silently treating it as a
		// plain failure would hide a torn write. Read-only methods
		// (GET/PROPFIND/OPTIONS) have no such risk and are far more
		// commonly cancelled in normal use (e.g. an interrupted `ls`
		// or `find`), so they're left to the existing -T-gated
		// tracing instead of adding noise here.
		if ctxErr := req.Context().Err(); ctxErr != nil {
			switch req.Method {
			case "PUT", "PATCH", "DELETE", "MKCOL", "MOVE":
				fmt.Fprintf(os.Stderr,
					"webdavfs: %s %s: request %v (remote may already have applied it if the body was sent)\n",
					req.Method, req.URL.Path, ctxErr)
			}
		}
	} else if !statusIsValid(resp) {
		err = davToErrno(&DavError{
			Message: resp.Status,
			Code: resp.StatusCode,
			Location: resp.Header.Get("Location"),
		})
		// Callers return on err without touching the body, so release
		// the connection here: a body that is never closed pins one of
		// the maxconns connections for good.
		io.Copy(io.Discard, io.LimitReader(resp.Body, errorBodyDrain))
		resp.Body.Close()
		resp.Body = http.NoBody
	}
	return
}

// newTransport builds the HTTP transport from the connection options.
func (d *DavClient) newTransport() *http.Transport {
	// Override some values from DefaultTransport.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = d.MaxIdleConns
	tr.IdleConnTimeout = d.IdleTimeout
	tr.DisableCompression = true
	// The server speaks HTTP/1.1. Behind a proxy that offers h2,
	// maxconns and maxidleconns would stop meaning TCP connections
	// and the dropped-connection handling would not apply.
	if !d.HTTP2 {
		tr.ForceAttemptHTTP2 = false
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	tr.TLSHandshakeTimeout = dialTimeout
	tr.DialContext = (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext
	if d.MaxConns > 0 {
		// The semaphore below caps concurrent DAV requests, but the
		// transport itself has no hard connection limit by default -
		// give it one too, so "maxconns" actually bounds the number
		// of TCP connections, not just in-flight requests.
		tr.MaxConnsPerHost = d.MaxConns
	}
	if d.TLSSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return tr
}

func (d *DavClient) Mount() (err error) {
	if d.cc == nil {
		d.Url = stripLastSlash(d.Url)
		var u *url.URL
		u, err = url.ParseRequestURI(d.Url)
		if err != nil {
			return
		}
		d.base = u.Path

		if d.MaxConns > 0 {
			d.davSem = make(davSem, d.MaxConns)
		}
		tr := d.newTransport()
		d.cc = &http.Client{
			Timeout: d.Timeout,
			Transport: tr,
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return errors.New("400 Will not follow redirect")
			},
		}
	}
	req, err := d.buildRequest(context.Background(), "OPTIONS", "/")
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "*/*")
	resp, err := d.do(req)
	defer drainBody(resp)
	if err != nil {
		return
	}
	if !statusIsValid(resp) {
		err = errors.New(resp.Status)
		return
	}

	// Parse headers.
	d.Methods = mapLine(getHeader(resp.Header, "Allow"))
	d.DavSupport = mapLine(getHeader(resp.Header, "Dav"))

	// Is this apache with mod_dav?
	isApache := strings.Index(resp.Header.Get("Server"), "Apache") >= 0
	if isApache && d.DavSupport["<http://apache.org/dav/propset/fs/1>"] {
		d.IsApache = true
	}

	// Does this server supoort sabredav-partialupdate ?
	if d.DavSupport["sabredav-partialupdate"] {
		d.IsSabre = true
	}

	if !d.DavSupport["1"] {
		err = errors.New("not a webdav server")
	}

	// check if it exists and is a directory.
	if err == nil {
		var dnode Dnode
		dnode, err = d.Stat(context.Background(), "/")
		if err == nil && !dnode.IsDir {
			err = errors.New(d.Url + " is not a directory")
		}
	}

	return
}

func (d *DavClient) PropFind(ctx context.Context, path string, depth int, props []string) (ret []*Props, err error) {

	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()

	if trace(T_WEBDAV) {
		tPrintf("Propfind(%s, %d, %v)", path, depth, props)
		defer func() {
			if err != nil {
				tPrintf("Propfind: %v", err)
				return
			}
			tPrintf("Propfind: returns %v", tJson(ret))
		}()
	}

	a := append([]string{}, `<?xml version="1.0" encoding="utf-8" ?><D:propfind xmlns:D='DAV:'>`)
	if len(props) == 0 {
		a = append(a, "<D:prop>")
		a = append(a, mostProps)
		if d.DavSupport["redirectrefs"] {
			a = append(a, "<D:reftarget/>")
		}
		a = append(a, "</D:prop>")
	} else if len(props) == 1 && props[0] == "allprop" {
		a = append(a, "<D:allprop/>")
	} else {
		a = append(a, "<D:prop>")
		for _, s := range props {
			a = append(a, "<D:" + s + "/>")
		}
		a = append(a, "</D:prop>")
	}
	a = append(a, `</D:propfind>`)
	x := strings.Join(a, "")

	req, err := d.buildRequest(ctx, "PROPFIND", path, x)
	if err != nil {
		return
	}
	dp := "0"
	if depth > 0 {
		dp = "1"
	}
	req.Header.Set("Content-Type", "text/xml")
	req.Header.Set("Depth", dp)
	if d.DavSupport["redirectrefs"] {
		req.Header.Set("Apply-To-Redirect-Ref", "T")
	}
	resp, err := d.do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()

	if !statusIsValid(resp) {
		err = errors.New(resp.Status)
		return
	}

	obj, err := readMultiStatus(ctx, resp.Body)
	if err != nil {
		return
	}
	if obj.Responses == nil || len(obj.Responses) == 0 {
		err = errors.New("XML decode error")
		return
	}

	prefix := d.base + path
	if depth == 0 {
		prefix = dirName(prefix)
		if prefix != "/" {
			prefix += "/"
		}
	}

	for _, respTag := range obj.Responses {
		if respTag.Propstat == nil || respTag.Propstat.Props == nil {
			err = errors.New("XML decode error")
			return
		}
		props := respTag.Propstat.Props
		props.Etag = quoteETag(props.Etag)

		// make sure collection hrefs end in '/'
		if props.ResourceType_.Collection != nil {
			props.ResourceType = "collection"
			respTag.Href = addSlash(respTag.Href)
		}
		name, ok := stripHrefPrefix(respTag.Href, prefix)
		if !ok {
			continue
		}
		// maybe a symlink.
		if props.ResourceType_.RedirectRef != nil {
			h := props.RefTarget_.Href
			if h == nil {
				continue
			}
			props.ResourceType = "redirectref"
			props.RefTarget = *h
		}
		props.Name = name
		ret = append(ret, props)
	}
	return
}

func (d *DavClient) PropFindWithRedirect(ctx context.Context, path string, depth int, props []string) (ret []*Props, err error) {
	ret, err = d.PropFind(ctx, path, depth, props)

	// did we get a redirect?
	if daverr, ok := err.(*DavError); ok {
		if daverr.Code / 100 != 3 || daverr.Location == "" {
			return
		}
		url, err2 := url.ParseRequestURI(daverr.Location)
		if err2 != nil {
			return
		}
		// if it's just a "this is a directory" redirect, retry.
		if url.Path == d.base + path + "/" {
			ret, err = d.PropFind(ctx, path + "/", depth, props)
		}
	}
	return
}

func (d *DavClient) Readdir(ctx context.Context, path string, detail bool) (ret []Dnode, err error) {

	if trace(T_WEBDAV) {
		tPrintf("Readdir(%s, %v", path, detail)
		defer func() {
			if err != nil {
				tPrintf("Readdir: %v", err)
				return
			}
			tPrintf("Readdir: returns %v", tJson(ret))
		}()
	}

	path = addSlash(path)
	props, err := d.PropFind(ctx, path, 1, nil)
	if err != nil {
		return
	}
	for _, p := range props {
		name := stripLastSlash(p.Name)
		if name == "" || name == "/" {
			name = "."
		}
		if strings.Index(name, "/") >= 0 {
			continue
		}
		if !validEntryName(name) {
			continue
		}
		if name == "._.DS_Store" || name == ".DS_Store" {
			continue
		}
		n := Dnode{
			Name: name,
			IsDir: p.ResourceType == "collection",
			IsLink: p.ResourceType == "redirectref",
			Target: p.RefTarget,
		}
		if detail {
			n.ETag = strongETag(p.Etag)
			n.Mtime = parseTime(p.LastModified)
			n.Ctime = parseTime(p.CreationDate)
			if n.IsLink {
				n.Size = uint64(len(n.Target))
			} else {
				n.Size, _ = strconv.ParseUint(p.ContentLength, 10, 64)
			}
		}
		ret = append(ret, n)
	}
	return
}

func (d *DavClient) Stat(ctx context.Context, path string) (ret Dnode, err error) {

	if trace(T_WEBDAV) {
		tPrintf("Stat(%s)", path)
		defer func() {
			if err != nil {
				tPrintf("Stat: %v", err)
				return
			}
			tPrintf("Readdir: returns %v", tJson(ret))
		}()
	}

	props, err := d.PropFindWithRedirect(ctx, path, 0, nil)
	if err != nil {
		return
	}
	if len(props) != 1 {
		err = errors.New("500 PropFind error")
		return
	}
	p := props[0]
	size, _ := strconv.ParseUint(p.ContentLength, 10, 64)
	ret = Dnode{
		Name: stripLastSlash(p.Name),
		IsDir: p.ResourceType == "collection",
		Mtime: parseTime(p.LastModified),
		Ctime: parseTime(p.CreationDate),
		Size: size,
		ETag: strongETag(p.Etag),
	}
	return
}

func (d *DavClient) Get(ctx context.Context, path string) (data []byte, err error) {
	if trace(T_WEBDAV) {
		tPrintf("Get(%s)", path)
		defer func() {
			if err != nil {
				tPrintf("Get: %v", err)
				return
			}
			tPrintf("Get: returns %d bytes", len(data))
		}()
	}

	return d.GetRange(ctx, path, -1, -1)
}

func (d *DavClient) GetRange(ctx context.Context, path string, offset int64, length int) (data []byte, err error) {
	return d.GetRangeIf(ctx, path, offset, length, "")
}

// GetRangeIf is GetRange with a guard: if etag is not empty the request
// carries If-Match, so a file that was replaced on the server since the tag
// was read gives 412 (ESTALE) instead of bytes of the new file glued to
// bytes of the old one.
func (d *DavClient) GetRangeIf(ctx context.Context, path string, offset int64, length int, etag string) (data []byte, err error) {
	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()

	if trace(T_WEBDAV) && length >= 0 {
		tPrintf("GetRange(%s, %d, %d)", path, offset, length)
		defer func() {
			if err != nil {
				tPrintf("GetRange: %v", err)
				return
			}
			tPrintf("GetRange: returns %d bytes", len(data))
		}()
	}
	partial := offset >= 0 && length >= 0
	left := d.Retries
	for {
		var retry bool
		data, retry, err = d.getRangeOnce(ctx, path, offset, length, partial, etag, &left)
		// doRetry already retries a connection that drops before the
		// response. This covers one that drops while the body is
		// being read, from the same budget.
		if !retry || left <= 0 || ctx.Err() != nil {
			if retry {
				statRetryGaveUp.Add(1)
			}
			return
		}
		attempt := d.Retries - left + 1
		left--
		statRetries.Add(1)
		if trace(T_WEBDAV) {
			tPrintf("GetRange(%s, %d, %d): %v, retry %d of %d", path, offset, length, err, attempt, d.Retries)
		}
		if !d.retryWait(ctx, attempt) {
			return
		}
	}
}

// parseContentRange reads "bytes first-last/total"; total is -1 for "*".
func parseContentRange(h string) (first, last, total int64, ok bool) {
	var t string
	if n, _ := fmt.Sscanf(h, "bytes %d-%d/%s", &first, &last, &t); n != 3 {
		return 0, 0, 0, false
	}
	total = -1
	if t != "*" {
		v, err := strconv.ParseInt(t, 10, 64)
		if err != nil {
			return 0, 0, 0, false
		}
		total = v
	}
	return first, last, total, first >= 0 && last >= first
}

// getRangeOnce makes one GET. retry is true if the failure was a connection
// that broke off halfway through the body, which is safe to try again.
func (d *DavClient) getRangeOnce(ctx context.Context, path string, offset int64, length int, partial bool, etag string, left *int) (data []byte, retry bool, err error) {
	req, err := d.buildRequest(ctx, "GET", path)
	if err != nil {
		return
	}
	if partial {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset + int64(length) - 1))
	}
	if etag != "" {
		req.Header.Set("If-Match", etag)
	}
	resp, err := d.doRetry(req, left)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	statGets.Add(1)

	if !statusIsValid(resp) {
		err = errors.New(resp.Status)
		return
	}
	if !partial {
		data, err = ioutil.ReadAll(io.LimitReader(resp.Body, maxGetBody+1))
		if err == nil && len(data) > maxGetBody {
			data, err = nil, errors.New("answer too large")
		}
		statBytes.Add(int64(len(data)))
		return
	}
	if resp.StatusCode != 206 {
		err = davToErrno(&DavError{
			Message: "416 Range Not Satisfiable",
			Code: 416,
		})
		return
	}
	// Check that this is the range we asked for, and nothing more: a
	// server that sends a different range, or a huge body, must not be
	// believed or buffered.
	first, last, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
	if !ok || first != offset || last-first+1 > int64(length) {
		err = fmt.Errorf("unexpected Content-Range %q for bytes %d-%d", resp.Header.Get("Content-Range"), offset, offset+int64(length)-1)
		return
	}
	want := int(last - first + 1)
	if want < length && total >= 0 && last+1 < total {
		// Fewer bytes than asked, and not because the file ended.
		retry, err = true, io.ErrUnexpectedEOF
		return
	}
	buf := make([]byte, want)
	n, rerr := io.ReadFull(resp.Body, buf)
	statBytes.Add(int64(n))
	if rerr != nil {
		retry, err = connectionDropped(rerr), rerr
		return
	}
	data = buf
	return
}

func (d *DavClient) Mkcol(ctx context.Context, path string) (err error) {
	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()

	if trace(T_WEBDAV) {
		tPrintf("Mkcol(%s)", path)
		defer func() {
			if err != nil {
				tPrintf("Mkcol: %v", err)
				return
			}
			tPrintf("Mkcol: OK")
		}()
	}
	req, err := d.buildRequest(ctx, "MKCOL", path)
	if err != nil {
		return
	}
	resp, err := d.do(req)
	defer drainBody(resp)
	if err != nil {
		return
	}
	return
}

func (d *DavClient) Delete(ctx context.Context, path string) (err error) {
	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()

	if trace(T_WEBDAV) {
		tPrintf("Delete(%s)", path)
		defer func() {
			if err != nil {
				tPrintf("Delete: %v", err)
				return
			}
			tPrintf("Delete: OK")
		}()
	}
	req, err := d.buildRequest(ctx, "DELETE", path)
	if err != nil {
		return
	}
	resp, err := d.do(req)
	defer drainBody(resp)
	if err != nil {
		return
	}
	return
}

func (d *DavClient) Move(ctx context.Context, oldPath, newPath string) (err error) {
	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()

	if trace(T_WEBDAV) {
		tPrintf("Move(%s, %s)", oldPath, newPath)
		defer func() {
			if err != nil {
				tPrintf("Move: %v", err)
				return
			}
			tPrintf("Move: OK")
		}()
	}
	req, err := d.buildRequest(ctx, "MOVE", oldPath)
	if err != nil {
		return
	}
	if oldPath[len(oldPath)-1] == '/' {
		req.Header.Set("Overwrite", "F")
	} else {
		req.Header.Set("Overwrite", "T")
	}
	req.Header.Set("Destination", joinPath(d.Url, newPath))
	resp, err := d.do(req)
	defer drainBody(resp)
	if err != nil {
		return
	}
	if resp.StatusCode == 207 {
		// multipart response means there were errors.
		err = davToErrno(&DavError{
			Message: "500 unexpected error during MOVE",
			Code: 500,
		})
	}
	return
}

// https://blog.sphere.chronosempire.org.uk/2012/11/21/webdav-and-the-http-patch-nightmare
func (d *DavClient) apachePutRange(ctx context.Context, path string, data []byte, offset int64, create bool, excl bool) (created bool, err error) {
	if trace(T_WEBDAV) {
		tPrintf("apachePutRange(%s, %d, %d, %v, %v)", path, len(data), offset, create, excl)
		defer func() {
			if err != nil {
				tPrintf("apachePutRange: %v", err)
				return
			}
			tPrintf("apachePutRange: OK, created: %v", created)
		}()
	}
	req, err := d.buildRequest(ctx, "PUT", path, data)

	end := offset + int64(len(data)) - 1
	if end < offset {
		end = offset
	}
	if create {
		if excl {
			req.Header.Set("If-None-Match", "*")
		}
	} else {
		req.Header.Set("If-Match", "*")
	}
	req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/*", offset, end))

	resp, err := d.do(req)
	defer drainBody(resp)
	if err != nil {
		return
	}
	created = resp.StatusCode == 201
	return
}

// http://sabre.io/dav/http-patch/
func (d *DavClient) sabrePutRange(ctx context.Context, path string, data []byte, offset int64, create bool, excl bool) (created bool, err error) {

	if trace(T_WEBDAV) {
		tPrintf("sabrePutRange(%s, %d, %d, %v, %v)", path, len(data), offset, create, excl)
		defer func() {
			if err != nil {
				tPrintf("sabrePutRange: %v", err)
				return
			}
			tPrintf("sabrePutRange: OK, created: %v", created)
		}()
	}

	req, err := d.buildRequest(ctx, "PATCH", path, data)

	if create {
		if excl {
			req.Header.Set("If-None-Match", "*")
		}
	} else {
		req.Header.Set("If-Match", "*")
	}
	req.Header.Set("Content-Type", "application/x-sabredav-partialupdate")
	req.Header.Set("X-Update-Range", fmt.Sprintf("bytes=%d-", offset))

	resp, err := d.do(req)
	defer drainBody(resp)
	if err != nil {
		return
	}
	created = resp.StatusCode == 201
	return
}

func (d *DavClient) PutRange(ctx context.Context, path string, data []byte, offset int64, create bool, excl bool) (created bool, err error) {
	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()
	if d.IsSabre {
		return d.sabrePutRange(ctx, path, data, offset, create, excl)
	}
	if d.IsApache {
		return d.apachePutRange(ctx, path, data, offset, create, excl)
	}
	err = davToErrno(&DavError{
		Message: "405 Method Not Allowed",
		Code: 405,
	})
	return
}

func (d *DavClient) CanPutRange() bool {
	return (d.IsSabre || d.IsApache) && !d.PutDisabled
}

func (d *DavClient) Put(ctx context.Context, path string, data []byte, create bool, excl bool) (created bool, err error) {
	if err = d.semAcquire(ctx); err != nil {
		return
	}
	defer d.semRelease()

	if !d.CanPutRange() {
		err = davToErrno(&DavError{
			Message: "405 Method Not Allowed",
			Code: 405,
		})
		return
	}

	req, err := d.buildRequest(ctx, "PUT", path, data)
	if create {
		if excl {
			req.Header.Set("If-None-Match", "*")
		}
	} else {
		req.Header.Set("If-Match", "*")
	}
	resp, err := d.do(req)
	if err != nil {
		return
	}
	created = resp.StatusCode == 201
	defer resp.Body.Close()
	return
}

