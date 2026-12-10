package fetch

import (
	"bytes"
	"regexp"
)

// JS-rendering detection: distinguishes "thin extraction" from "the page
// actually is thin". The signal is *extraction output* relative to what a
// client-rendered page looks like — empty shell + framework markers + low
// text density.
var (
	spaMarkers = []string{
		`id="root"`, `id="app"`, `id="__next"`, `id="___gatsby"`,
		`id="__nuxt"`, `data-reactroot`, `ng-app`, `ng-version`,
		`window.__NEXT_DATA__`, `window.__NUXT__`, `data-server-rendered`,
		`data-v-app`, `ember-view`,
	}
	// cfChallengeRe matches text only a real challenge/interstitial page
	// carries. The bare "challenge-platform" script path is deliberately NOT
	// here: Cloudflare injects /cdn-cgi/challenge-platform/ into ordinary,
	// fully server-rendered pages for bot scoring (see weakChallengeMarker).
	cfChallengeRe = regexp.MustCompile(`(?i)just a moment|checking your browser|cf-chl-|_cf_chl_opt|attention required|verify you are human|click the button below to continue shopping|automated access to amazon data`)
	scriptBlockRe = regexp.MustCompile(`(?is)<script[^>]*>.*?</script>`)
)

// weakChallengeMarker is the Cloudflare bot-management script path — present
// on challenge pages, but also on healthy ones. Alone it proves nothing; it
// only counts when the body is thin (see NeedsRender).
var weakChallengeMarker = []byte("challenge-platform")

// NeedsRender reports whether a fetched page is probably client-rendered —
// three signals, any sufficient when extraction came back thin:
//  1. a JS challenge (Cloudflare "Just a moment…"; the bare
//     challenge-platform script only counts alongside a thin body)
//  2. an SPA container shell (id="root"/"app"/__next + friends)
//  3. a script-dominated body — >50% of bytes inside <script> tags, the
//     data-embedded-JS pattern (var data=[...] + jQuery render)
func NeedsRender(rawHTML []byte, extractedLen int) bool {
	if cfChallengeRe.Match(rawHTML) {
		return true
	}
	if extractedLen > 800 {
		return false // real content made it through — not an empty shell
	}
	if extractedLen < 400 {
		if bytes.Contains(rawHTML, weakChallengeMarker) {
			return true // thin body + Cloudflare script: very likely a challenge shell
		}
		var markers int
		for _, m := range spaMarkers {
			if bytes.Contains(rawHTML, []byte(m)) {
				markers++
			}
		}
		if markers >= 1 {
			return true
		}
		if len(rawHTML) > 0 {
			var scriptBytes int
			for _, m := range scriptBlockRe.FindAll(rawHTML, -1) {
				scriptBytes += len(m)
			}
			if float64(scriptBytes)/float64(len(rawHTML)) > 0.5 {
				return true
			}
		}
		// Custom-element shells (Lit/web components — e.g. Reddit's
		// <shreddit-app>) carry no classic SPA marker and little inline
		// script, but a non-trivial page producing ~zero text is almost
		// always JS-gated. Render is the fix, so flag it.
		if extractedLen < 60 && len(rawHTML) > 3000 {
			return true
		}
	}
	return false
}

// IsChallenge reports whether rawHTML is a bot-challenge page rather than
// content — distinct from NeedsRender because rendering is the *fix*, not
// just the signal.
func IsChallenge(rawHTML []byte) bool {
	return cfChallengeRe.Match(rawHTML)
}
