package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/self-deprecated/eve/internal/client"
	"github.com/self-deprecated/eve/internal/config"
	"github.com/self-deprecated/eve/internal/sizeguard"
	"github.com/self-deprecated/eve/internal/source"
)

// lastUpload is where this checkout's last accepted upload is recorded, and whether the server can
// rebuild an archive from a delta against it.
type lastUpload struct {
	path   string
	deltas bool
}

// manifestPath is per server and workspace: a server has its own uploads.
func manifestPath(server, workspace string) string {
	sum := sha256.Sum256([]byte(server + "\x00" + workspace))
	return filepath.Join(config.StateDir(), "uploads", hex.EncodeToString(sum[:16])+".manifest")
}

// sendDelta uploads only what changed since the last upload. It reports whether the server now has
// the archive; when it doesn't, for whatever reason, the caller sends it whole, and any error that
// matters comes up again there.
func (l lastUpload) sendDelta(ctx context.Context, env *Env, c *client.Client, root string, info source.PackInfo) bool {
	if !l.deltas {
		return false
	}
	base, err := source.LoadManifest(l.path)
	if err != nil || base.SHA256 == info.SHA256 {
		return false
	}
	tmp, err := os.CreateTemp("", "eve-delta-*.tar.zst")
	if err != nil {
		return false
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	defer func() { _ = tmp.Close() }()
	if err := source.PackDelta(root, base.Entries, info.Entries, tmp, maxDelta(info.Bytes)); err != nil {
		return false // not worth it, or a file changed since it was packed
	}
	size, err := tmp.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	if !env.JSON {
		_, _ = fmt.Fprintf(env.Err, "uploading %s of changes (%d files, %s in all)\n", sizeguard.FormatBytes(size), info.Stats.Files, sizeguard.FormatBytes(info.Bytes))
	}
	for range 2 {
		err := c.PostDelta(ctx, info.SHA256, base.SHA256, io.NewSectionReader(tmp, 0, size), size)
		if err == nil {
			return true
		}
		var refused *client.APIError
		if errors.As(err, &refused) {
			return false
		}
		if ctx.Err() == nil {
			_, _ = fmt.Fprintf(env.Err, "eve: sending the changes broke off (%v)\n", cause(err))
		}
		// The connection broke, perhaps after the server had everything. On a link that drops, a
		// second small upload is a better bet than the whole archive.
		have, err := c.HasSource(ctx, info.SHA256)
		if err != nil || have {
			return have
		}
	}
	return false
}

// maxDelta is the largest delta worth sending instead of an archive of size full. Rebuilding costs
// the server the same whatever the delta's size (0.8 s for a 47 MB archive, 1.7 s for a 32 MB one of
// 20,000 text files), so at half the size a delta still wins on links up to roughly 75-230 Mbit/s.
func maxDelta(full int64) int64 { return full / 2 }
