package eventmaterials

import (
	"net/url"
	"strings"
)

// Kinds of a video link as a public page shows it (the tour feed, migration
// 0253). A provider video is embedded through EmbedURL, a direct video file
// is played by the page's own player, anything else is a plain link.
const (
	VideoKindYouTube = "youtube"
	VideoKindVimeo   = "vimeo"
	VideoKindRutube  = "rutube"
	VideoKindMP4     = "mp4"
	VideoKindLink    = "link"
)

// directVideoExts are the path endings read as a direct video file.
var directVideoExts = []string{".mp4", ".webm", ".m4v"}

// PublicVideo maps a stored video link to its public kind and the address a
// page plays it from. youtube / vimeo / rutube get the privacy-friendly embed
// of EmbedURL; an id that no longer matches its provider is a plain link. An
// https link whose path ends in .mp4, .webm or .m4v is "mp4" and plays from
// the link itself. Every other link is "link" with no embed (nil).
func PublicVideo(provider string, videoID *string, rawURL string) (kind string, embed *string) {
	switch provider {
	case ProviderYouTube, ProviderVimeo, ProviderRutube:
		if videoID == nil {
			return VideoKindLink, nil
		}
		e := EmbedURL(provider, *videoID)
		if e == "" {
			return VideoKindLink, nil
		}
		return provider, &e
	}
	if IsDirectVideoFile(rawURL) {
		u := rawURL
		return VideoKindMP4, &u
	}
	return VideoKindLink, nil
}

// IsDirectVideoFile reports whether an https link points at a video file by
// the ending of its path (case-insensitive; the query and fragment are
// ignored).
func IsDirectVideoFile(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
		return false
	}
	p := strings.ToLower(u.Path)
	for _, ext := range directVideoExts {
		if strings.HasSuffix(p, ext) {
			return true
		}
	}
	return false
}
