package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/fogpipe/cloud-cli/pkg/client"
)

// A website is served compressed from forms a deploy writes beside each file,
// <path>.br and <path>.gz, which the platform picks between per request.

// webEncoding is one compressed form: the suffix it is stored under and the
// Content-Encoding it is served with.
type webEncoding struct {
	ext, name string
	encode    func([]byte) ([]byte, error)
}

var webEncodings = []webEncoding{
	{".br", "br", func(b []byte) ([]byte, error) {
		return encodeWith(b, func(w io.Writer) (io.WriteCloser, error) {
			return brotli.NewWriterLevel(w, brotli.BestCompression), nil
		})
	}},
	{".gz", "gzip", func(b []byte) ([]byte, error) {
		return encodeWith(b, func(w io.Writer) (io.WriteCloser, error) {
			return gzip.NewWriterLevel(w, gzip.BestCompression)
		})
	}},
}

func encodeWith(b []byte, open func(io.Writer) (io.WriteCloser, error)) ([]byte, error) {
	var out bytes.Buffer
	w, err := open(&out)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(b); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// compressibleExts are the types worth a compressed form; images and fonts are
// compressed already.
var compressibleExts = map[string]bool{
	".html": true, ".htm": true, ".css": true, ".js": true, ".mjs": true, ".json": true,
	".map": true, ".svg": true, ".xml": true, ".txt": true, ".wasm": true,
}

// minCompressSize is the smallest file given a compressed form: below it the
// response fits one packet either way.
const minCompressSize = 1024

func compressible(rel string) bool { return compressibleExts[strings.ToLower(path.Ext(rel))] }

// formOf splits a compressed form into the file it encodes and its encoding;
// ok is false for anything that is not one.
func formOf(rel string) (string, webEncoding, bool) {
	for _, enc := range webEncodings {
		if file, found := strings.CutSuffix(rel, enc.ext); found && compressible(file) {
			return file, enc, true
		}
	}
	return "", webEncoding{}, false
}

// websitePlan is what a deploy does with every file of the directory and of
// the live version.
type websitePlan struct {
	upload, carry, drop []string
}

// planWebsite decides what the new version holds. A deploy writes into a fresh
// version prefix, so nothing reaches it unless it is uploaded or carried: a
// live file held out of the upload by a filter is carried, as a filtered
// `storage sync` leaves it in place, and with keepExtra so is a live file no
// longer present locally. Every other live file not uploaded is dropped.
//
// A compressed form goes where its file goes, whatever the filters say of the
// form's own name: beside an uploaded file only the directory's own form is
// good, since the live one may encode other bytes, and beside a carried file
// only the live one is.
func planWebsite(live, local map[string]fileMeta, rules []filterRule, keepExtra bool) websitePlan {
	governs := func(rel string) string {
		if file, _, ok := formOf(rel); ok {
			_, isLocal := local[file]
			_, isLive := live[file]
			if isLocal || isLive {
				return file
			}
		}
		return rel
	}
	uploaded := func(rel string) bool {
		_, present := local[rel]
		return present && includedByFilters(rules, rel)
	}
	plan := websitePlan{upload: []string{}, carry: []string{}, drop: []string{}}
	for rel := range local {
		if uploaded(governs(rel)) {
			plan.upload = append(plan.upload, rel)
		}
	}
	for rel := range live {
		file := governs(rel)
		switch {
		case uploaded(file):
		case !includedByFilters(rules, file), keepExtra:
			plan.carry = append(plan.carry, rel)
		default:
			plan.drop = append(plan.drop, rel)
		}
	}
	sort.Strings(plan.upload)
	sort.Strings(plan.carry)
	sort.Strings(plan.drop)
	return plan
}

// webForm is a compressed form generated for an uploaded file.
type webForm struct {
	rel  string
	body []byte
}

// generateForms compresses one file into every form the directory does not
// hold itself, keeping only those smaller than the file.
func generateForms(dir, rel string, local map[string]fileMeta) ([]webForm, error) {
	if !compressible(rel) || local[rel].size < minCompressSize {
		return nil, nil
	}
	missing := []webEncoding{}
	for _, enc := range webEncodings {
		if _, held := local[rel+enc.ext]; !held {
			missing = append(missing, enc)
		}
	}
	if len(missing) == 0 {
		return nil, nil
	}
	body, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}
	forms := []webForm{}
	for _, enc := range missing {
		encoded, err := enc.encode(body)
		if err != nil {
			return nil, err
		}
		if len(encoded) < len(body) {
			forms = append(forms, webForm{rel: rel + enc.ext, body: encoded})
		}
	}
	return forms, nil
}

type formsResult struct {
	forms []webForm
	err   error
}

// compressAll generates the forms of every file, several at once, and hands
// them over in the order the files were given. A file holds its slot until its
// forms are taken, so no more than a slot's worth is ever in memory.
func compressAll(ctx context.Context, dir string, rels []string, local map[string]fileMeta) func() ([]webForm, error) {
	slots := make(chan struct{}, runtime.GOMAXPROCS(0))
	results := make([]chan formsResult, len(rels))
	for i := range results {
		results[i] = make(chan formsResult, 1)
	}
	go func() {
		for i, rel := range rels {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func() {
				forms, err := generateForms(dir, rel, local)
				results[i] <- formsResult{forms, err}
			}()
		}
	}()
	next := 0
	return func() ([]webForm, error) {
		r := <-results[next]
		next++
		<-slots
		return r.forms, r.err
	}
}

// uploadWebsite writes the planned files into the new version's prefix, each
// followed by the forms generated for it. A dry run compresses too: whether a
// form is kept depends on what it comes to.
func uploadWebsite(ctx context.Context, c *client.Client, dir string, b *client.Bucket, next int, rels []string, local map[string]fileMeta, put putOpts, dryrun bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	names := []string{}
	for _, rel := range rels {
		if _, _, isForm := formOf(rel); !isForm {
			names = append(names, rel)
		}
	}
	warnUnmatchedCacheRules(put.cacheRules, names)

	take := compressAll(ctx, dir, rels, local)
	var forms []webForm
	done, taken := 0, false
	return retryOnAuth(func(refresh bool) error {
		cli, bkt, err := bucketS3Client(ctx, c, b.Name, refresh)
		if err != nil {
			return err
		}
		dst := &remote{cli: cli, bucket: bkt, name: b.Name}
		for ; done < len(rels); done, taken = done+1, false {
			rel := rels[done]
			if !taken {
				if forms, err = take(); err != nil {
					return err
				}
				taken = true
			}
			if err := uploadWebsiteFile(ctx, dst, dir, next, rel, forms, put, dryrun); err != nil {
				return err
			}
		}
		return nil
	})
}

func uploadWebsiteFile(ctx context.Context, dst *remote, dir string, next int, rel string, forms []webForm, put putOpts, dryrun bool) error {
	prefix := websitePrefix(next)
	if _, _, isForm := formOf(rel); isForm {
		src := filepath.Join(dir, filepath.FromSlash(rel))
		f, err := os.Open(src)
		if err != nil {
			return err
		}
		defer f.Close()
		return putWebsiteForm(ctx, dst, prefix, rel, f, "copy", src, put, dryrun)
	}
	if err := syncCopyOne(ctx, nil, false, dir, "", dst, true, "", prefix, rel, dryrun, put); err != nil {
		return err
	}
	for _, form := range forms {
		src := filepath.Join(dir, filepath.FromSlash(rel))
		if err := putWebsiteForm(ctx, dst, prefix, form.rel, bytes.NewReader(form.body), "compress", src, put, dryrun); err != nil {
			return err
		}
	}
	return nil
}

// putWebsiteForm uploads a compressed form under the headers of the file it
// encodes, plus its encoding.
func putWebsiteForm(ctx context.Context, dst *remote, prefix, rel string, body io.Reader, verb, src string, put putOpts, dryrun bool) error {
	file, enc, _ := formOf(rel)
	key := joinKey(prefix, rel)
	if !dryrun {
		in := putInput(dst.bucket, key, body, contentTypeFor(file), put.cacheControlFor(file))
		in.ContentEncoding = &enc.name
		if _, err := manager.NewUploader(dst.cli).Upload(ctx, in); err != nil {
			return err
		}
	}
	logTransfer(verb, src, dst.url(key), dryrun)
	return nil
}
