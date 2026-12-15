package cli

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlanWebsiteCarry(t *testing.T) {
	live := map[string]fileMeta{"index.html": {}, "assets/app.js": {}, "old.txt": {}, "game/x.wasm": {}}
	local := map[string]fileMeta{"index.html": {}, "assets/app.js": {}}
	exclude := []filterRule{{glob: mustGlob(t, "game/*")}}

	carry, drop := planWebsiteCarry(live, local, nil, false)
	assert.Empty(t, carry)
	assert.Equal(t, []string{"game/x.wasm", "old.txt"}, drop)

	carry, drop = planWebsiteCarry(live, local, exclude, false)
	assert.Equal(t, []string{"game/x.wasm"}, carry)
	assert.Equal(t, []string{"old.txt"}, drop)

	carry, drop = planWebsiteCarry(live, local, exclude, true)
	assert.Equal(t, []string{"game/x.wasm", "old.txt"}, carry)
	assert.Empty(t, drop)

	include := []filterRule{{glob: mustGlob(t, "*")}, {include: true, glob: mustGlob(t, "index.html")}}
	carry, drop = planWebsiteCarry(live, local, include, false)
	assert.Equal(t, []string{"assets/app.js", "game/x.wasm", "old.txt"}, carry)
	assert.Empty(t, drop)

	carry, drop = planWebsiteCarry(map[string]fileMeta{}, local, exclude, true)
	assert.Empty(t, carry)
	assert.Empty(t, drop)
}

func TestCopyWithinBucketKeepsMetadata(t *testing.T) {
	type req struct{ method, path, source, directive string }
	got := []req{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, req{r.Method, r.URL.EscapedPath(), r.Header.Get("X-Amz-Copy-Source"), r.Header.Get("X-Amz-Metadata-Directive")})
		_, _ = w.Write([]byte(`<CopyObjectResult><ETag>"e"</ETag></CopyObjectResult>`))
	}))
	defer srv.Close()
	cli := s3.New(s3.Options{
		Region:       "garage",
		BaseEndpoint: aws.String(srv.URL),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider("k", "s", ""),
	})

	require.NoError(t, copyWithinBucket(context.Background(), cli, "bkt", "v3/game/a b.wasm", "v4/game/a b.wasm"))

	assert.Equal(t, []req{{http.MethodPut, "/bkt/v4/game/a%20b.wasm", "bkt/v3/game/a%20b.wasm", "COPY"}}, got)
}
