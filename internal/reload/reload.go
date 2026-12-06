// Package reload reloads pages in the browser during development: when the
// application restarts with new code, and when a view in resources/views
// changes, which the application reads again without a restart.
//
// Each page that loads Vite's development server gets a script with the
// version it was rendered at. The script listens to [Path], which sends
// the current version when it connects and whenever a view changes.
// A version that differs from the page's reloads the page, unless a
// listener of the document's cancelable laravel:reload event prevents it.
// When the application restarts, the stream drops, and the script
// reconnects to the new process, whose version differs.
package reload

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"html"
	"io/fs"
	"iter"
	"path/filepath"
	"time"
)

// Path is the stream's path, served in debug mode.
const Path = "/_laravel/reload"

// interval is how often the stream checks the views.
const interval = 200 * time.Millisecond

// boot identifies this process.
var boot = func() string {
	bytes := make([]byte, 8)
	_, _ = rand.Read(bytes)

	return hex.EncodeToString(bytes)
}()

// Versions yields the application's version under base, and again
// whenever a view changes, until ctx is done.
func Versions(ctx context.Context, base string) iter.Seq[string] {
	return func(yield func(string) bool) {
		current := version(base)
		if !yield(current) {
			return
		}

		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if latest := version(base); latest != current {
					current = latest
					if !yield(current) {
						return
					}
				}
			}
		}
	}
}

func version(base string) string {
	return fmt.Sprintf("%s-%d", boot, viewsChanged(base).UnixNano())
}

func viewsChanged(base string) time.Time {
	var latest time.Time
	_ = filepath.WalkDir(filepath.Join(base, "resources", "views"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, err := entry.Info(); err == nil && info.ModTime().After(latest) {
			latest = info.ModTime()
		}

		return nil
	})

	return latest
}

// Script returns the script that reloads the page, with the version the
// page renders at. A nonce that isn't empty goes in the script's nonce
// attribute, so a Content Security Policy that names it allows the script.
func Script(base, nonce string) string {
	attributes := ""
	if nonce != "" {
		attributes = ` nonce="` + html.EscapeString(nonce) + `"`
	}

	return `<script type="module"` + attributes + `>
if (!window.__laravelReload) {
    window.__laravelReload = true;
    let version = "` + version(base) + `";
    const connect = () => {
        const source = new EventSource("` + Path + `");
        source.addEventListener("version", (event) => {
            if (event.data === version) return;
            version = event.data;
            if (document.dispatchEvent(new Event("laravel:reload", { cancelable: true }))) location.reload();
        });
        source.onerror = () => {
            source.close();
            setTimeout(connect, 500);
        };
    };
    connect();
}
</script>`
}
