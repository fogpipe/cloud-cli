package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func recordingS3(t *testing.T) (*remote, map[string]string) {
	t.Helper()
	got := map[string]string{}
	mu := sync.Mutex{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			mu.Lock()
			got[strings.TrimPrefix(r.URL.Path, "/bkt/")] = r.Header.Get("Cache-Control")
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	cli := s3.New(s3.Options{
		Region:       "garage",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("k", "s", ""),
	})
	return &remote{cli: cli, bucket: "bkt", name: "site"}, got
}

func TestCacheRulesMatchTheSitePathNotTheVersionedKey(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"index.html", "version.txt", "asyncgame-abc.js"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644))
	}
	rules, err := parseCacheControlFlags([]string{
		"version.txt=no-cache",
		"index.html=no-store",
		"asyncgame-*=public, max-age=31536000, immutable",
		"*=private",
	})
	require.NoError(t, err)
	dst, got := recordingS3(t)
	put := putOpts{webCache: true, cacheRules: rules}

	for _, rel := range []string{"index.html", "version.txt", "asyncgame-abc.js"} {
		require.NoError(t, syncCopyOne(context.Background(), nil, false, dir, "", dst, true, "fps://site/v3/", "v3/", rel, false, put))
	}

	assert.Equal(t, map[string]string{
		"v3/index.html":       "no-store",
		"v3/version.txt":      "no-cache",
		"v3/asyncgame-abc.js": "public, max-age=31536000, immutable",
	}, got)
}

func TestUploadLocalTreeMatchesRelativePaths(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "sv"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sv", "index.html"), []byte("x"), 0o644))
	rules, err := parseCacheControlFlags([]string{"sv/*=no-cache"})
	require.NoError(t, err)
	dst, got := recordingS3(t)

	require.NoError(t, uploadLocalTree(context.Background(), dir, dst, "deep/prefix", nil, false, false, "copy", putOpts{cacheRules: rules}))

	assert.Equal(t, map[string]string{"deep/prefix/sv/index.html": "no-cache"}, got)
}

func TestWarnUnmatchedCacheRules(t *testing.T) {
	rules, err := parseCacheControlFlags([]string{"index.html=no-cache", "versoin.txt=no-cache"})
	require.NoError(t, err)
	r, w, err := os.Pipe()
	require.NoError(t, err)
	stderr := os.Stderr
	os.Stderr = w
	warnUnmatchedCacheRules(rules, []string{"index.html", "version.txt"})
	os.Stderr = stderr
	require.NoError(t, w.Close())
	out, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "warning: --cache-control \"versoin.txt=no-cache\" matched no file\n", string(out))
}
