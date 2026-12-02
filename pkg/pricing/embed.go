package pricing

import (
	_ "embed"
	"sync"
)

//go:embed catalog.json
var embeddedCatalogJSON []byte

var (
	defaultCatalogOnce sync.Once
	defaultCatalog     *Catalog
	defaultCatalogErr  error
)

// DefaultCatalog returns the parsed, validated embedded pricing catalog.
// The returned *Catalog must be treated as read-only by callers.
func DefaultCatalog() (*Catalog, error) {
	defaultCatalogOnce.Do(func() {
		defaultCatalog, defaultCatalogErr = ParseCatalog(embeddedCatalogJSON)
	})
	return defaultCatalog, defaultCatalogErr
}

// EmbeddedCatalogJSON returns a copy of the raw embedded catalog.json bytes.
func EmbeddedCatalogJSON() []byte {
	out := make([]byte, len(embeddedCatalogJSON))
	copy(out, embeddedCatalogJSON)
	return out
}
