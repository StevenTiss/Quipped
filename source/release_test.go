package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestRelease(t *testing.T) {
	app := []byte("a new version")
	served, answer := app, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path != "/latest":
			w.Write(served)
		case answer == "":
			http.NotFound(w, r)
		default:
			fmt.Fprint(w, answer)
		}
	}))
	defer srv.Close()
	oldAPI, oldFrom := releaseAPI, downloadFrom
	defer func() { releaseAPI, downloadFrom = oldAPI, oldFrom }()
	releaseAPI, downloadFrom = srv.URL+"/latest", srv.URL+"/"
	ctx := context.Background()

	if _, err := latestRelease(ctx); !errors.Is(err, errNoRelease) {
		t.Fatal("nothing posted:", err)
	}
	asset := func(url, digest string) string {
		return fmt.Sprintf(`{"tag_name":"v1.1","assets":[{"name":"notes.txt","state":"uploaded","size":3},{"name":"Quipped.exe","state":"uploaded","size":%d,"digest":%q,"browser_download_url":%q}]}`, len(app), digest, url)
	}
	sum := fmt.Sprintf("sha256:%x", sha256.Sum256(app))
	for name, a := range map[string]string{"another site": asset("https://example.com/Quipped.exe", sum), "no digest": asset(srv.URL+"/x", ""), "no app": `{"tag_name":"v2","assets":[]}`} {
		answer = a
		if _, err := latestRelease(ctx); !errors.Is(err, errNoRelease) {
			t.Fatal(name, err)
		}
	}
	answer = asset(srv.URL+"/x", sum)
	r, err := latestRelease(ctx)
	if err != nil || r.tag != "v1.1" {
		t.Fatal(r, err)
	}
	dst, last := filepath.Join(t.TempDir(), "new.exe"), 0
	if err := r.download(ctx, dst, func(p int) { last = p }); err != nil || last != 100 {
		t.Fatal(err, last)
	}
	if s, _ := fileSum(dst); s != r.sum {
		t.Fatal(s)
	}
	for _, bad := range []string{"something else", "a new versio", "a new version and more"} {
		served = []byte(bad)
		if err := r.download(ctx, dst, func(int) {}); err == nil {
			t.Fatal("accepted", bad)
		}
		if _, err := os.Stat(dst); err == nil {
			t.Fatal("kept a bad download")
		}
	}
}
