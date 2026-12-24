package main

// Finding and downloading new versions. A copy without a source folder looks
// at the project's GitHub page now and then for a newer Quipped.exe. Nothing is
// downloaded until the button is pressed.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

var (
	releaseAPI   = "https://api.github.com/repos/StevenTiss/Quipped/releases/latest"
	downloadFrom = "https://github.com/"
)

const releaseFile = "Quipped.exe"

// release is the newest version on GitHub.
type release struct {
	tag, url string
	sum      string // SHA-256, as GitHub worked it out when the file was posted
	size     int64
}

var errNoRelease = errors.New("there's no version to download on GitHub right now")

func latestRelease(ctx context.Context) (release, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := get(ctx, releaseAPI)
	if err != nil {
		return release{}, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound { // nothing posted yet
		return release{}, errNoRelease
	}
	if res.StatusCode != http.StatusOK {
		return release{}, fmt.Errorf("GitHub answered %s", res.Status)
	}
	var in struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name   string `json:"name"`
			State  string `json:"state"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&in); err != nil {
		return release{}, err
	}
	for _, a := range in.Assets {
		sum, ok := strings.CutPrefix(a.Digest, "sha256:")
		if !strings.EqualFold(a.Name, releaseFile) || a.State != "uploaded" || !ok || len(sum) != 64 ||
			!strings.HasPrefix(a.URL, downloadFrom) || a.Size <= 0 || a.Size > 200<<20 {
			continue
		}
		tag := []rune(in.Tag)
		if len(tag) > 24 {
			tag = tag[:24]
		}
		return release{string(tag), a.URL, strings.ToLower(sum), a.Size}, nil
	}
	return release{}, errNoRelease
}

func get(ctx context.Context, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Quipped")
	return http.DefaultClient.Do(req)
}

// download saves the release as dst, and keeps it only if it's exactly the
// file GitHub described.
func (r release) download(ctx context.Context, dst string, progress func(percent int)) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	res, err := get(ctx, r.url)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the download failed: GitHub answered %s", res.Status)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer func() {
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			os.Remove(dst)
		}
	}()
	h := sha256.New()
	buf := make([]byte, 128<<10)
	body := io.LimitReader(res.Body, r.size+1)
	for done, last := int64(0), -1; ; {
		n, rerr := body.Read(buf)
		if _, err := f.Write(buf[:n]); err != nil {
			return err
		}
		h.Write(buf[:n])
		done += int64(n)
		if p := int(done * 100 / r.size); p != last && p <= 100 {
			last = p
			progress(p)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("the download was cut off: %w", rerr)
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != r.sum {
		return errors.New("the download didn't match the file on GitHub, so it wasn't used. Try again in a moment.")
	}
	return nil
}

func fileSum(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	_, err = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), err
}
