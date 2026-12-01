package buildpush

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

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
		f, err := os.Open(revisionFile)
		if err != nil {
			return fail(KindConfig, fmt.Errorf("revision file: %w", err))
		}
		b, err := io.ReadAll(io.LimitReader(f, 4*maxRevisionBytes))
		f.Close()
		if err != nil {
			return fail(KindConfig, fmt.Errorf("revision file: %w", err))
		}
		// The revision is a label for people. One that is not a plain label
		// is reported as none: the image is still saved.
		if revision = strings.TrimSpace(string(b)); !ValidRevision(revision) {
			revision = ""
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

// ValidRevision says s is a revision label as the platform reports one: at
// most 256 bytes of valid UTF-8 with no control characters. It may be empty.
func ValidRevision(s string) bool {
	if len(s) > maxRevisionBytes || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
