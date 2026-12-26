package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/self-deprecated/eve/internal/api"
	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/sizeguard"
	"github.com/self-deprecated/eve/internal/source"
)

// lastUpload is what is known of this checkout's last accepted upload.
type lastUpload struct {
	path string // of the manifest
	base source.Manifest
	send bool // whether to try a delta against base
}

// deltaRest is how long a checkout sends whole archives after a delta that failed for a reason
// that would recur.
const deltaRest = 24 * time.Hour

// loadLastUpload reads the manifest, of which there is one per server and workspace: a server has
// its own uploads.
func loadLastUpload(server, workspace string, v api.VersionInfo) *lastUpload {
	sum := sha256.Sum256([]byte(server + "\x00" + workspace))
	l := &lastUpload{path: filepath.Join(config.StateDir(), "uploads", hex.EncodeToString(sum[:16])+".manifest")}
	base, err := source.LoadManifest(l.path)
	if err != nil {
		return l
	}
	if rest := time.Until(base.Refused.Add(deltaRest)); rest <= 0 || rest > deltaRest { // over, or the clock was set back
		base.Refused = time.Time{}
	}
	l.base = base
	// On the build Mac itself there is no network to spare.
	l.send = base.Refused.IsZero() && server != client.LocalServer && v.DeltaFormat != "" && v.DeltaFormat == source.DeltaFormat()
	return l
}

// sendDelta uploads only what changed since the last upload. It reports whether the server now has
// the archive; when it doesn't, for whatever reason, the caller sends it whole, and any error that
// matters comes up again there. Before that it has sent at most deltaBudget.
func (l *lastUpload) sendDelta(ctx context.Context, env *Env, up *client.Upload, root string, info source.PackInfo) bool {
	if !l.send || l.base.SHA256 == info.SHA256 {
		return false
	}
	base, budget := l.base, deltaBudget(info.Bytes)
	tmp, err := os.CreateTemp("", "eve-delta-*.tar.zst")
	if err != nil {
		return false
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	defer func() { _ = tmp.Close() }()
	if err := source.PackDelta(root, base.Entries, info.Entries, tmp, budget); err != nil {
		return false // not worth it, or a file changed since it was packed
	}
	size, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	if !env.JSON {
		_, _ = fmt.Fprintf(env.Err, "uploading %s of changes (%d files, %s in all)\n", sizeguard.FormatBytes(size), info.Stats.Files, sizeguard.FormatBytes(info.Bytes))
	}
	for tries := int64(1); tries <= 2 && tries*size <= budget; tries++ {
		err := up.Delta(ctx, base.SHA256, tmp, size)
		if err == nil {
			return true
		}
		var refused *client.APIError
		if errors.As(err, &refused) {
			if refused.Status != http.StatusNotFound && refused.Status != http.StatusServiceUnavailable {
				// Saved at once, in case the whole upload doesn't get through.
				l.base.Refused = time.Now()
				_ = l.base.Save(l.path)
			}
			return false
		}
		stalled := errors.Is(err, client.ErrStalled)
		if ctx.Err() == nil {
			_, _ = fmt.Fprintf(env.Err, "eve: sending the changes broke off (%v)\n", cause(err))
		}
		// The connection broke, perhaps after the server had everything. On a link that drops, a
		// second small upload is a better bet than the whole archive.
		have, err := up.Has(ctx)
		if err != nil || have {
			return have
		}
		if stalled {
			break // it had its time
		}
	}
	// Recorded only once the whole archive got through: then the link was not to blame.
	l.base.Refused = time.Now()
	return false
}

// deltaBudget is how many bytes of deltas may be sent, all attempts together, in place of an
// archive of size full: what a submit can cost more than a whole upload. Larger deltas save little
// anyway, as rebuilding takes the server as long for a large delta as for a small one.
func deltaBudget(full int64) int64 { return min(full/8, source.MaxDeltaBytes) }
