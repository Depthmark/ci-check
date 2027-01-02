// Package ghclient does on GitHub what a job needs: it reads the files of a
// commit, and writes a check run on it. Each is done with a token for that
// repository and that one permission.
package ghclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	ghkit "github.com/depthmark/go-ghkit"
	"github.com/google/go-github/v93/github"

	"github.com/depthmark/ci-check/internal/check"
)

const (
	// maxReadFiles and maxReadBytes bound those whose content is read. They
	// are configuration files: more of them is an attack or a mistake. The
	// paths of a whole repository are not bounded: GitHub cuts a tree that is
	// too large, and that is the only limit that applies to them.
	maxReadFiles = 500
	maxReadBytes = 5 << 20

	filesTimeout  = 2 * time.Minute
	optInsTimeout = 30 * time.Second
	writeTimeout  = 30 * time.Second
)

// Head is the commit of a pull request that a job checks. The webhook has
// checked each name: go-github does not escape them.
type Head struct {
	InstallationID int64
	Owner, Repo    string
	DefaultBranch  string
	Number         int
	SHA            string

	// Fork says that the commit comes from another repository, whose ignore
	// files do not count.
	Fork bool
}

const forkSuffix = "/fork"

// ExternalID is what a check run keeps of h, because GitHub does not name the
// pull request of a fork when it asks to run one again.
func (h Head) ExternalID() string {
	id := strconv.Itoa(h.Number)
	if h.Fork {
		id += forkSuffix
	}
	return id
}

// SetExternalID reads back what ExternalID wrote.
func (h *Head) SetExternalID(id string) error {
	number, fork := strings.CutSuffix(id, forkSuffix)
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 {
		return errors.New("it holds no pull request number")
	}
	h.Number, h.Fork = n, fork
	return nil
}

// Client is one GitHub App. It is safe for concurrent use.
type Client struct {
	app    *ghkit.App
	apiURL string
}

// New returns the client of app, whose REST API is at apiURL.
func New(app *ghkit.App, apiURL string) *Client { return &Client{app: app, apiURL: apiURL} }

func (c *Client) rest(h Head, permission, level string) (*github.Client, error) {
	transport, err := c.app.InstallationTransport(nil, h.InstallationID, ghkit.TokenRequest{
		Permissions:  map[string]string{permission: level},
		Repositories: []string{h.Repo},
	})
	if err != nil {
		return nil, fmt.Errorf("asking for %s:%s: %w", permission, level, err)
	}
	client, err := github.NewClient(github.WithTransport(transport), github.WithURLs(&c.apiURL, &c.apiURL))
	if err != nil {
		return nil, fmt.Errorf("building the client: %w", err)
	}
	return client, nil
}

// OptIns returns the check.OptInFile of h, and that of the default branch: a
// pull request can ask for one more check, and not for one less. A file that is
// not there is nil.
func (c *Client) OptIns(ctx context.Context, h Head) (head, base []byte, err error) {
	ctx, cancel := context.WithTimeout(ctx, optInsTimeout)
	defer cancel()
	gh, err := c.rest(h, "contents", "read")
	if err != nil {
		return nil, nil, err
	}
	if head, err = optIns(ctx, gh, h, h.SHA); err != nil {
		return nil, nil, err
	}
	// By its full name, so that a tag of the same name is not read.
	if base, err = optIns(ctx, gh, h, "refs/heads/"+h.DefaultBranch); err != nil {
		return nil, nil, err
	}
	return head, base, nil
}

func optIns(ctx context.Context, gh *github.Client, h Head, ref string) ([]byte, error) {
	file, _, resp, err := gh.Repositories.GetContents(ctx, h.Owner, h.Repo, check.OptInFile, &github.RepositoryContentGetOptions{Ref: ref})
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s at %s: %w", check.OptInFile, ref, err)
	}
	if file == nil {
		return nil, fmt.Errorf("%s at %s is a folder", check.OptInFile, ref)
	}
	content, err := file.GetContent()
	if err != nil {
		return nil, fmt.Errorf("decoding %s at %s: %w", check.OptInFile, ref, err)
	}
	return []byte(content), nil
}

// Files returns every file of h, with the content of those that in names. It uses
// the API and not an archive, from which a pull request can leave files out
// with a .gitattributes. Links and submodules are left out, but one that in
// includes is an error: a runner follows an action.yml that is a link, and the
// check must not pass over what it did not read.
func (c *Client) Files(ctx context.Context, h Head, in check.Inputs) (map[string][]byte, error) {
	if len(in.Include) == 0 && len(in.IgnoreFiles) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, filesTimeout)
	defer cancel()
	gh, err := c.rest(h, "contents", "read")
	if err != nil {
		return nil, err
	}
	included, ignoring := check.Matcher(in.Include), check.Matcher(in.IgnoreFiles)
	files, blobs := map[string][]byte{}, map[string]*github.TreeEntry{}
	entries, err := tree(ctx, gh, h, h.SHA)
	if err != nil {
		return nil, fmt.Errorf("listing the files of the head: %w", err)
	}
	for _, e := range entries {
		if !regular(e) {
			if e.GetType() != "tree" && included(e.GetPath()) {
				return nil, fmt.Errorf("%q is a link", e.GetPath())
			}
			continue
		}
		// A fork's ignore file is not read, unless the check includes it: a
		// workflow may share its name, and it must be scanned.
		ignore := ignoring(e.GetPath())
		if ignore && h.Fork && !included(e.GetPath()) {
			continue
		}
		files[e.GetPath()] = nil
		if ignore || included(e.GetPath()) {
			blobs[e.GetPath()] = e
		}
	}
	if h.Fork {
		// By its full name, so that a tag of the same name is not read.
		entries, err := tree(ctx, gh, h, url.PathEscape("refs/heads/"+h.DefaultBranch))
		if err != nil {
			return nil, fmt.Errorf("listing the files of the default branch: %w", err)
		}
		for _, e := range entries {
			if regular(e) && ignoring(e.GetPath()) && !included(e.GetPath()) {
				blobs[e.GetPath()] = e
			}
		}
	}
	size := 0
	for _, e := range blobs {
		size += e.GetSize()
	}
	if len(blobs) > maxReadFiles || size > maxReadBytes {
		return nil, fmt.Errorf("too large: %d files to read, of %d bytes", len(blobs), size)
	}
	// shortcut: one request after the other, ask for them together when a repository has hundreds
	for path, e := range blobs {
		if files[path], _, err = gh.Git.GetBlobRaw(ctx, h.Owner, h.Repo, e.GetSHA()); err != nil {
			return nil, fmt.Errorf("reading %q: %w", path, err)
		}
	}
	return files, nil
}

// tree returns all that a commit holds.
func tree(ctx context.Context, gh *github.Client, h Head, ref string) ([]*github.TreeEntry, error) {
	t, _, err := gh.Git.GetTree(ctx, h.Owner, h.Repo, ref, true)
	if err != nil {
		return nil, err
	}
	if t.GetTruncated() {
		return nil, errors.New("too large: GitHub cut the list")
	}
	return t.Entries, nil
}

// regular reports whether e is a file, and no folder, link or submodule.
func regular(e *github.TreeEntry) bool { return e.GetMode() == "100644" || e.GetMode() == "100755" }

// Report writes a check run on h. It tries three times: a required check that
// never reports blocks its pull request.
func (c *Client) Report(ctx context.Context, h Head, run github.CreateCheckRunOptions) error {
	gh, err := c.rest(h, "checks", "write")
	if err != nil {
		return err
	}
	run.HeadSHA, run.ExternalID = h.SHA, new(h.ExternalID())
	write := func() error {
		ctx, cancel := context.WithTimeout(ctx, writeTimeout)
		defer cancel()
		_, _, err := gh.Checks.CreateCheckRun(ctx, h.Owner, h.Repo, run)
		return err
	}
	for _, wait := range []time.Duration{time.Second, 5 * time.Second} {
		if err = write(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(wait):
		}
	}
	if err = write(); err != nil {
		return fmt.Errorf("writing the check run: %w", err)
	}
	return nil
}
