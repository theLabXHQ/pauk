package engine

import (
	"bufio"
	"os"
	"strings"

	"github.com/theLabXHQ/pauk/internal/discover"
	"github.com/theLabXHQ/pauk/internal/urlx"
)

// Content discovery: paths that nothing on the site names, asked for by
// name. Only with Config.Wordlist. Every answer is a guess and is judged
// against the server's answer for a made-up name, so a catch-all server or
// one that answers 403 to everything does not fill the list.

// builtinWords are high-yield entries of the common content-discovery
// lists: administrative and diagnostic endpoints, API descriptions,
// configuration and version-control leftovers, and the usual directories.
// Nothing destructive: no logout, delete or install paths.
var builtinWords = strings.Fields(`
admin administrator admin/login adminer.php api api/v1 api/v2 api/v3 api-docs apidocs api/docs api/swagger.json
swagger swagger-ui swagger-ui.html swagger.json swagger.yaml openapi.json openapi.yaml v1 v2 v3 rest services
graphql graphiql playground altair metrics prometheus health healthz healthcheck readyz livez status ping version info
server-status server-info actuator actuator/health actuator/info actuator/env actuator/mappings actuator/metrics
.git/HEAD .git/config .gitignore .svn/entries .hg/requires .DS_Store .env .env.local .env.production .htaccess
web.config crossdomain.xml clientaccesspolicy.xml security.txt .well-known/security.txt humans.txt
.well-known/openid-configuration .well-known/oauth-authorization-server .well-known/change-password .well-known/assetlinks.json
.well-known/apple-app-site-association package.json composer.json Dockerfile docker-compose.yml README.md CHANGELOG.md
backup backups bak old dev test tmp temp debug console dashboard config configuration settings private internal
login signin register signup account accounts profile users user upload uploads file-upload files download downloads
export import reports report logs log support help docs documentation assets static public media ftp data
search feed rss atom.xml sitemap_index.xml cgi-bin phpinfo.php info.php wp-json wp-admin/ wp-login.php xmlrpc.php
elmah.axd trace.axd jenkins phpmyadmin/ oauth auth sso saml socket.io/ ws cart orders
`)

// maxWords bounds a word list read from a file.
const maxWords = 20000

func loadWordlist(spec string) ([]string, error) {
	if spec == "" {
		return nil, nil
	}
	if spec == "builtin" {
		return builtinWords, nil
	}
	f, err := os.Open(spec)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() && len(out) < maxWords {
		w := strings.TrimSpace(sc.Text())
		if w == "" || strings.HasPrefix(w, "#") || strings.ContainsAny(w, " \t") {
			continue
		}
		out = append(out, strings.TrimPrefix(w, "/"))
	}
	return out, sc.Err()
}

// guessPaths asks for every word under dir (a URL ending in "/") once.
func (e *Engine) guessPaths(dir string, parent *job) {
	if len(e.words) == 0 || !e.strs.Add("wl|"+dir) {
		return
	}
	for _, w := range e.words {
		if riskyWords(w) || endsSessionPath(w) {
			continue
		}
		e.gate(discover.Candidate{URL: dir + w, Kind: discover.KindLink, Source: "wordlist", Tag: "guess", Conf: discover.Inferred}, parent)
	}
}

func endsSessionPath(w string) bool { return logoutRe.MatchString("/" + w) }

// wordlistDirs are where the word list is tried on a host: its root, and
// each API base the crawl finds (a directory whose name is api, rest, v1 ...).
func (e *Engine) wordlistAt(u string, parent *job) {
	if len(e.words) == 0 {
		return
	}
	pu, err := urlx.Parse(u)
	if err != nil {
		return
	}
	if ok, _ := e.scope.Decide(pu); !ok {
		return
	}
	segs := strings.Split(strings.Trim(pu.Path, "/"), "/")
	base := urlx.HostKey(pu) + "/"
	e.guessPaths(base, parent)
	for i, s := range segs {
		if i >= 3 {
			break
		}
		base += s + "/"
		switch strings.ToLower(s) {
		case "api", "rest", "v1", "v2", "v3", "services", "service", "svc":
			e.guessPaths(base, parent)
		}
	}
}
