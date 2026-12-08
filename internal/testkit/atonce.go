package testkit

import (
	"io"
	"net/http"
	"sync"
	"testing"
)

// AtOnce sends the requests at the same moment, each from a goroutine of its own, and returns
// the answers in the order of the requests, for races such as two posts with one key, or a
// done that crosses an ack (Rust's tokio::join! and JoinSet). Build them with API.Request, or
// by hand for a browser's form post. A redirect comes back as the answer, as a form post sees
// it.
func AtOnce(t testing.TB, reqs ...*http.Request) []Resp {
	t.Helper()
	type answer struct {
		resp Resp
		err  error
	}
	answers := make([]answer, len(reqs))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, req := range reqs {
		wg.Go(func() {
			<-start
			res, err := noRedirects.Do(req)
			if err != nil {
				answers[i].err = err
				return
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			answers[i] = answer{Resp{Status: res.StatusCode, Header: res.Header, Body: data}, err}
		})
	}
	close(start)
	wg.Wait()
	resps := make([]Resp, len(reqs))
	for i, a := range answers {
		if a.err != nil {
			t.Fatalf("%s %s: %v", reqs[i].Method, reqs[i].URL.Path, a.err)
		}
		resps[i] = a.resp
	}
	return resps
}
