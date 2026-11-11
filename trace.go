
package main

import (
	"errors"
	"encoding/json"
	"fmt"
	"os"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	T_WEBDAV	= 1 << iota
	T_HTTP_REQUEST
	T_HTTP_HEADERS
	T_FUSE
	T_LOCK
)

var traceOptions = uint32(0)
var timeFmt = "2006-01-02 15:04:05"
var traceFile *os.File

var traceChan = make(chan string, 8)

// There is one global traceChan, so there must be exactly one goroutine
// reading it. Every traceOpts call used to start another reader and never
// stopped the old ones: a line could be taken by a stale reader that wrote it
// to an already replaced (or deleted) file, which made the trace file miss
// lines and TestTraceOptsWithoutTraceOptions fail on repeated runs.
var (
	loggerMu   sync.Mutex
	loggerStop chan struct{}
	loggerDone chan struct{}
)

func startLogger (file *os.File, fileName string) {
	loggerMu.Lock()
	defer loggerMu.Unlock()
	if loggerStop != nil {
		close(loggerStop)
		<-loggerDone
	}
	stop, done := make(chan struct{}), make(chan struct{})
	loggerStop, loggerDone = stop, done
	go func() {
		defer close(done)
		for {
			var line string
			select {
			case line = <-traceChan:
			case <-stop:
				return
			}

			if file == traceFile {
				// first check if file was unlinked-
				// if so, stop logging.
				var fi, fi2 syscall.Stat_t
				err := syscall.Fstat(int(file.Fd()), &fi)
				if fi.Nlink == 0 {
					traceOptions = 0
					syscall.Ftruncate(int(file.Fd()), 0)
					file, _, _ = openDevNull()
				} else {
					// or, see if file was renamed.
					// if so, reopen.
					err = syscall.Stat(fileName, &fi2)
					if err != nil || fi.Ino != fi2.Ino {
						fh, err := unprivOpenFile(fileName,
							os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
						if err == nil {
							file = fh
						}
					}
				}
			}

			if file != nil {
				file.Write([]byte(line))
			}
		}
	}()
}

func trace(flags uint32) bool {
	return (traceOptions & flags) > 0
}

func tPrintf(format string, args ...interface{}) {
	t := time.Now().Format(timeFmt) + " "
	s := fmt.Sprintf(format, args...)
	if strings.Index(s, "\n") < 0 {
		s = t + s + "\n"
	} else {
		lines := strings.Split(s, "\n")
		l2 := []string{}
		for _, l := range lines {
			l2 = append(l2, t + l + "\n")
		}
		s = strings.Join(l2, "")
	}
	traceChan <- s
}

func tJson(obj interface{}) string {
	r, err := json.Marshal(obj)
	if err == nil {
		return string(r)
	}
	return fmt.Sprintf("%+v", obj)
}

func tHeaders(hdrs http.Header, prefix string) string {
	h := []string{}
	r := []string{}
	for n := range hdrs {
		h = append(h, n)
	}
	sort.Strings(h)
	for _, m := range h {
		val := strings.Join(hdrs[m], "\n")
		switch strings.ToLower(m) {
		case "authorization", "proxy-authorization", "cookie", "set-cookie":
			val = "<redacted>"
		}
		r = append(r, prefix + m + ": " + val + "\n")
	}
	return strings.Join(r, "")
}

func unprivOpenFile(name string, flag int, perm os.FileMode) (fh *os.File, err error) {
	ruid := syscall.Getuid()
	euid := syscall.Geteuid()
	if ruid != euid {
		defer runtime.UnlockOSThread()
		runtime.LockOSThread()
		err = syscall.Setreuid(euid, ruid)
		if err != nil {
			return
		}
	}
	fh, err = os.OpenFile(name, flag, perm)
	if ruid != euid {
		err2 := syscall.Setreuid(ruid, euid)
		if err2 != nil {
			if err == nil {
				fh.Close()
			}
			err = err2
		}
	}
	return
}

func traceredirectStdoutErr() {
	if traceFile == nil {
		return
	}
	Dup2(int(traceFile.Fd()), 1)
	Dup2(int(traceFile.Fd()), 2)
}

func traceOpts(opt string, fn string) (err error)  {
	if opt == "" {
		// Still start a logger even with no trace options: tPrintf() is
		// called unconditionally from a couple of places (e.g. Forget()'s
		// sanity-check warnings), and traceChan is only an 8-slot buffer.
		// Without a goroutine draining it, the 9th unconditional tPrintf
		// call blocks forever - and since some callers hold nd.Lock()
		// (the single global filesystem mutex) while logging, that stalls
		// every other FUSE operation, not just the one that logged.
		// Post-daemonize, os.Stdout is dup2'd to /dev/null (see Detach()),
		// so this is a safe, silent discard in the normal case.
		//
		// With a trace file (-F or tracefile=) but no trace options, open
		// the file anyway. Nothing is traced (traceOptions stays 0), but
		// traceredirectStdoutErr() then points stdout and stderr at it, so
		// the unconditional messages and, above all, the stack trace of a
		// panic end up there instead of in /dev/null. Without this a
		// crashed daemon leaves no trace at all. Not being able to open the
		// file is reported (the parent relays it to mount(8)) but must not
		// keep the filesystem from mounting.
		if fn != "" {
			fh, ferr := unprivOpenFile(fn, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
			if ferr == nil {
				traceFile = fh
				startLogger(traceFile, fn)
				return
			}
			fmt.Fprintf(os.Stderr, "%s: cannot open trace file %s: %v\n", progname, fn, ferr)
		}
		startLogger(os.Stdout, "stdout")
		return
	}
	opts := strings.Split(opt, ",")
	for _, o := range(opts) {
		switch o {
		case "webdav":
			traceOptions |= T_WEBDAV
		case "httpreq":
			traceOptions |= T_HTTP_REQUEST
		case "httphdr":
			traceOptions |= T_HTTP_HEADERS
		case "fuse":
			traceOptions |= T_FUSE
		case "locking":
			traceOptions |= T_LOCK
		default:
			err = errors.New("unknown trace option: " + o)
			return
		}
	}
	if traceOptions == 0 || fn == "" {
		startLogger(os.Stdout, "stdout")
		return
	}
	traceFile, err = unprivOpenFile(fn, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err == nil {
		startLogger(traceFile, fn)
	} else {
		startLogger(os.Stdout, "stdout")
	}
	return
}

