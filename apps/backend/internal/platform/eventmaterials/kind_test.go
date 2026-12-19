package eventmaterials

import "testing"

func strp(s string) *string { return &s }

func TestPublicVideo(t *testing.T) {
	cases := []struct {
		name      string
		provider  string
		videoID   *string
		url       string
		wantKind  string
		wantEmbed string // "" = nil
	}{
		{"youtube", ProviderYouTube, strp("dQw4w9WgXcQ"), "https://youtu.be/dQw4w9WgXcQ", VideoKindYouTube, "https://www.youtube-nocookie.com/embed/dQw4w9WgXcQ"},
		{"vimeo", ProviderVimeo, strp("76979871"), "https://vimeo.com/76979871", VideoKindVimeo, "https://player.vimeo.com/video/76979871"},
		{"rutube", ProviderRutube, strp("0123456789abcdef0123456789abcdef"), "https://rutube.ru/video/0123456789abcdef0123456789abcdef/", VideoKindRutube, "https://rutube.ru/play/embed/0123456789abcdef0123456789abcdef"},
		{"youtube with a broken id is a link", ProviderYouTube, strp("../x"), "https://youtu.be/x", VideoKindLink, ""},
		{"youtube without id is a link", ProviderYouTube, nil, "https://youtu.be/x", VideoKindLink, ""},
		{"mp4", ProviderHTTPS, nil, "https://cdn.example.com/a/clip.mp4", VideoKindMP4, "https://cdn.example.com/a/clip.mp4"},
		{"webm upper case with query", ProviderHTTPS, nil, "https://cdn.example.com/CLIP.WEBM?x=1#t", VideoKindMP4, "https://cdn.example.com/CLIP.WEBM?x=1#t"},
		{"m4v", ProviderHTTPS, nil, "https://cdn.example.com/clip.m4v", VideoKindMP4, "https://cdn.example.com/clip.m4v"},
		{"mp4 only in the query is a link", ProviderHTTPS, nil, "https://example.com/watch?f=clip.mp4", VideoKindLink, ""},
		{"plain page", ProviderHTTPS, nil, "https://example.com/promo", VideoKindLink, ""},
		{"mov is a link", ProviderHTTPS, nil, "https://example.com/clip.mov", VideoKindLink, ""},
	}
	for _, c := range cases {
		kind, embed := PublicVideo(c.provider, c.videoID, c.url)
		if kind != c.wantKind {
			t.Errorf("%s: kind = %q, want %q", c.name, kind, c.wantKind)
		}
		switch {
		case c.wantEmbed == "" && embed != nil:
			t.Errorf("%s: embed = %q, want nil", c.name, *embed)
		case c.wantEmbed != "" && (embed == nil || *embed != c.wantEmbed):
			t.Errorf("%s: embed = %v, want %q", c.name, embed, c.wantEmbed)
		}
	}
}

func TestIsDirectVideoFile_RefusesNonHTTPS(t *testing.T) {
	for _, u := range []string{"http://example.com/a.mp4", "a.mp4", "", "https:///a.mp4"} {
		if IsDirectVideoFile(u) {
			t.Errorf("IsDirectVideoFile(%q) = true, want false", u)
		}
	}
}
