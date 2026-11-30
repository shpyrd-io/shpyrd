package buildpush

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/shpyrd-io/shpyrd/pkg/buildtrust"
)

// maxRevisionBytes bounds the revision file.
const maxRevisionBytes = 256

// Report is what the command writes to the termination log.
type Report struct {
	Image    string `json:"image"`
	Revision string `json:"revision"`
}

// UsageError is a failure of the command line, not of a push.
type UsageError struct{ msg string }

func (e *UsageError) Error() string { return e.msg }

// Main runs `shpyrd-server build-push`:
//
//	build-push --layout DIR --repository HOST/NAME --tag TAG
//	    [--docker-config FILE] [--insecure]
//	    [--revision-file FILE --termination-log FILE]
//
// It prints "<repository>@<digest>" to stdout. The trust bundle is the file
// named by the SSL_CERT_FILE variable. With --termination-log it also
// writes {"image": ..., "revision": ...} there, the revision being read
// from --revision-file; that requires both flags.
func Main(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("build-push", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var o Options
	var revisionFile, terminationLog string
	fs.StringVar(&o.Layout, "layout", "", "directory holding the build's OCI image layout")
	fs.StringVar(&o.Repository, "repository", "", "destination repository, host[:port]/name")
	fs.StringVar(&o.Tag, "tag", "", "destination tag")
	fs.StringVar(&o.DockerConfig, "docker-config", "", "docker config file with the registry credential")
	fs.BoolVar(&o.Insecure, "insecure", false, "use plain HTTP to the registry")
	fs.StringVar(&revisionFile, "revision-file", "", "file holding the revision to report")
	fs.StringVar(&terminationLog, "termination-log", "", "file to write the report to")
	if err := fs.Parse(args); err != nil {
		return &UsageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return &UsageError{"unexpected arguments"}
	}
	if o.Layout == "" || o.Repository == "" || o.Tag == "" {
		return &UsageError{"--layout, --repository and --tag are required"}
	}
	if (revisionFile == "") != (terminationLog == "") {
		return &UsageError{"--revision-file and --termination-log go together"}
	}
	o.TrustBundle = os.Getenv(buildtrust.EnvVar)

	var revision string
	if revisionFile != "" {
		b, err := os.ReadFile(revisionFile)
		if err != nil {
			return fail(KindConfig, fmt.Errorf("revision file: %w", err))
		}
		revision = strings.TrimSpace(string(b))
		if len(b) > maxRevisionBytes || !validRevision(revision) {
			return fail(KindConfig, errors.New("revision file: not a revision"))
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ref, err := Push(ctx, o)
	if err != nil {
		return err
	}
	if terminationLog != "" {
		b, _ := json.Marshal(Report{Image: ref, Revision: revision})
		if err := os.WriteFile(terminationLog, b, 0o644); err != nil {
			return fail(KindConfig, fmt.Errorf("termination log: %w", err))
		}
	}
	_, err = fmt.Fprintln(stdout, ref)
	return err
}

// validRevision says s is a revision as the platform records one: a commit,
// or the label of an uploaded archive (words, so spaces); it may be empty.
func validRevision(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '_', r == '-', r == '/', r == ' ':
		default:
			return false
		}
	}
	return true
}
