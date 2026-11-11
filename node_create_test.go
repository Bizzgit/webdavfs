package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"bazil.org/fuse"
)

// createServer accepts every PUT (201) and answers PROPFIND with statOK
// (a one-entry multistatus) or 404.
func createServer(t *testing.T, statOK bool) *DavClient {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "PUT", "PATCH": // PATCH: SabreDAV partial update, used by PutRange
			w.WriteHeader(http.StatusCreated)
		case "PROPFIND":
			if !statOK {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop>
<D:resourcetype/><D:getcontentlength>0</D:getcontentlength>
<D:getlastmodified>Mon, 02 Jan 2006 15:04:05 GMT</D:getlastmodified>
<D:getetag>"abc"</D:getetag></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, r.URL.Path)
		default:
			http.Error(w, "unsupported", http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(srv.Close)
	d := &DavClient{Url: srv.URL, IsSabre: true, MaxConns: 2, MaxIdleConns: 2,
		Timeout: 5 * time.Second, IdleTimeout: time.Minute}
	d.davSem = make(davSem, d.MaxConns)
	d.cc = &http.Client{Transport: d.newTransport()}
	return d
}

func createSetup(t *testing.T, statOK bool) *Node {
	oldDav, oldFS := dav, FS
	dav = createServer(t, statOK)
	FS = &WebdavFS{dirMode: os.ModeDir | 0555, fileMode: 0444, blockSize: 4096}
	t.Cleanup(func() { dav, FS = oldDav, oldFS })
	return &Node{Dnode: Dnode{IsDir: true}, Inode: 1, Child: map[string]*Node{}}
}

// The Stat that follows a successful PUT used to be declared with :=, which
// shadowed the named result err: when that Stat failed, Create returned
// (nil node, nil error) to the kernel instead of the error.
func TestCreateReportsErrorWhenStatAfterPutFails(t *testing.T) {
	parent := createSetup(t, false)
	node, handle, err := parent.Create(context.Background(),
		&fuse.CreateRequest{Name: "new.txt", Flags: fuse.OpenReadWrite | fuse.OpenCreate},
		&fuse.CreateResponse{})
	if err == nil {
		t.Fatalf("Create returned no error (node=%v handle=%v) although the file cannot be stat'ed", node, handle)
	}
	if node != nil || handle != nil {
		t.Errorf("Create returned node=%v handle=%v together with error %v", node, handle, err)
	}
	// The lock and the meta reference must be released: another operation
	// on the same directory must not block.
	done := make(chan struct{})
	go func() {
		parent.Lock()
		parent.Unlock()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("node mutex still held after a failed Create")
	}
	if parent.RefCount[RefMeta] != 0 {
		t.Errorf("meta refcount %d after a failed Create, want 0", parent.RefCount[RefMeta])
	}
}

func TestCreateSucceedsAndAddsNode(t *testing.T) {
	parent := createSetup(t, true)
	node, handle, err := parent.Create(context.Background(),
		&fuse.CreateRequest{Name: "new.txt", Flags: fuse.OpenReadWrite | fuse.OpenCreate},
		&fuse.CreateResponse{})
	if err != nil || node == nil || handle == nil {
		t.Fatalf("Create: node=%v handle=%v err=%v", node, handle, err)
	}
	parent.Lock()
	defer parent.Unlock()
	if parent.Child["new.txt"] == nil {
		t.Error("created file is not in the parent's Child map")
	}
}
