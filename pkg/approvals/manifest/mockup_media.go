package manifest

// MaxMockupArtifactBytes is the largest permitted size of one mockup file.
const MaxMockupArtifactBytes = 20 << 20

// MockupMediaType looks up the canonical upload media type for a mockup file's
// lower-case extension (including the leading dot). Unknown extensions return
// an empty string and false.
func MockupMediaType(ext string) (string, bool) {
	switch ext {
	case ".html":
		return "text/html", true
	case ".js", ".mjs":
		return "text/javascript", true
	case ".css":
		return "text/css", true
	case ".woff2":
		return "font/woff2", true
	case ".png":
		return "image/png", true
	case ".webp":
		return "image/webp", true
	case ".jpg":
		return "image/jpeg", true
	case ".svg":
		return "image/svg+xml", true
	case ".json":
		return "application/json", true
	default:
		return "", false
	}
}

// MockupMediaMaxBytes returns the upload size cap in bytes for a canonical
// mockup media type. It returns zero for other media types.
func MockupMediaMaxBytes(mediaType string) int64 {
	switch mediaType {
	case "text/html", "image/svg+xml":
		return 2 << 20
	case "text/css", "font/woff2":
		return 4 << 20
	case "text/javascript", "application/json":
		return 8 << 20
	case "image/png", "image/webp", "image/jpeg":
		return MaxMockupArtifactBytes
	default:
		return 0
	}
}
