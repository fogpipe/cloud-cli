package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type storedObject struct {
	body                              []byte
	contentType, cacheControl, encode string
}

func objectS3(t *testing.T) (*remote, map[string]storedObject) {
	t.Helper()
	got := map[string]storedObject{}
	mu := sync.Mutex{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPut {
			got[strings.TrimPrefix(r.URL.Path, "/bkt/")] = storedObject{body, r.Header.Get("Content-Type"), r.Header.Get("Cache-Control"), r.Header.Get("Content-Encoding")}
		}
	}))
	t.Cleanup(srv.Close)
	cli := s3.New(s3.Options{
		Region:                     "garage",
		BaseEndpoint:               aws.String(srv.URL),
		UsePathStyle:               true,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		Credentials:                credentials.NewStaticCredentialsProvider("k", "s", ""),
	})
	return &remote{cli: cli, bucket: "bkt", name: "site"}, got
}

func deployInto(t *testing.T, dst *remote, dir string, rules []filterRule, put putOpts, dryrun bool) {
	t.Helper()
	local, err := listMeta(context.Background(), nil, false, dir, "", true)
	require.NoError(t, err)
	rels := planWebsite(nil, local, rules, false).upload
	take := compressAll(context.Background(), dir, rels, local)
	for _, rel := range rels {
		forms, err := take()
		require.NoError(t, err)
		require.NoError(t, uploadWebsiteFile(context.Background(), dst, dir, 3, rel, forms, put, dryrun))
	}
}

func siteDir(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, body, 0o644))
	}
	return dir
}

func keysOf[V any](m map[string]V) []string {
	keys := []string{}
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func TestADeployStoresCompressedForms(t *testing.T) {
	text := bytes.Repeat([]byte("the quick brown fox "), 500)
	noise := make([]byte, 4096)
	_, _ = rand.Read(noise)
	dir := siteDir(t, map[string][]byte{
		"assets/app-a1b2c3d4.js": text,
		"game.wasm":              text,
		"game.wasm.br":           []byte("prebuilt"),
		"noise.wasm":             noise,
		"small.css":              []byte("a{}"),
		"logo.png":               text,
	})
	rules, err := parseCacheControlFlags([]string{"game.wasm=no-store"})
	require.NoError(t, err)
	dst, got := objectS3(t)

	deployInto(t, dst, dir, []filterRule{{glob: mustGlob(t, "*.br")}}, putOpts{webCache: true, cacheRules: rules}, false)

	assert.ElementsMatch(t, []string{
		"v3/assets/app-a1b2c3d4.js", "v3/assets/app-a1b2c3d4.js.br", "v3/assets/app-a1b2c3d4.js.gz",
		"v3/game.wasm", "v3/game.wasm.br", "v3/game.wasm.gz",
		"v3/noise.wasm", "v3/small.css", "v3/logo.png",
	}, keysOf(got))

	js, br, gz := got["v3/assets/app-a1b2c3d4.js"], got["v3/assets/app-a1b2c3d4.js.br"], got["v3/assets/app-a1b2c3d4.js.gz"]
	assert.Empty(t, js.encode)
	assert.Equal(t, "br", br.encode)
	assert.Equal(t, "gzip", gz.encode)
	for _, form := range []storedObject{br, gz} {
		assert.Equal(t, "text/javascript; charset=utf-8", form.contentType)
		assert.Equal(t, immutableCacheControl, form.cacheControl)
	}
	plain, err := io.ReadAll(brotli.NewReader(bytes.NewReader(br.body)))
	require.NoError(t, err)
	assert.Equal(t, text, plain)
	zr, err := gzip.NewReader(bytes.NewReader(gz.body))
	require.NoError(t, err)
	plain, err = io.ReadAll(zr)
	require.NoError(t, err)
	assert.Equal(t, text, plain)

	assert.Equal(t, storedObject{[]byte("prebuilt"), "application/wasm", "no-store", "br"}, got["v3/game.wasm.br"])
	assert.Equal(t, "no-store", got["v3/game.wasm.gz"].cacheControl)
}

func TestADryRunStoresNothing(t *testing.T) {
	dir := siteDir(t, map[string][]byte{"app.js": bytes.Repeat([]byte("x"), 5000), "app.js.gz": []byte("gz")})
	dst, got := objectS3(t)
	deployInto(t, dst, dir, nil, putOpts{webCache: true}, true)
	assert.Empty(t, got)
}

func TestAFormGoesWhereItsFileGoes(t *testing.T) {
	live := map[string]fileMeta{
		"app.js": {}, "app.js.br": {}, "app.js.gz": {},
		"x.wasm": {}, "x.wasm.br": {},
		"old.css": {}, "old.css.gz": {},
		"backup.tar.gz": {},
	}
	local := map[string]fileMeta{"app.js": {}, "app.js.br": {}, "x.wasm": {}, "x.wasm.br": {}, "lone.svg.br": {}}

	plan := planWebsite(live, local, []filterRule{{glob: mustGlob(t, "x.wasm")}}, false)
	assert.Equal(t, []string{"app.js", "app.js.br", "lone.svg.br"}, plan.upload)
	assert.Equal(t, []string{"x.wasm", "x.wasm.br"}, plan.carry)
	assert.Equal(t, []string{"backup.tar.gz", "old.css", "old.css.gz"}, plan.drop)

	plan = planWebsite(live, local, []filterRule{{glob: mustGlob(t, "*.br")}, {glob: mustGlob(t, "*.gz")}}, true)
	assert.Equal(t, []string{"app.js", "app.js.br", "x.wasm", "x.wasm.br"}, plan.upload)
	assert.Equal(t, []string{"backup.tar.gz", "old.css", "old.css.gz"}, plan.carry)
	assert.Empty(t, plan.drop)
}
