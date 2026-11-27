package jsx

import (
	"net/url"
	"testing"
)

func TestHashRouting(t *testing.T) {
	yes := []string{
		`Ma.forRoot(Ia,{useHash:!0})`,                                 // Angular, minified (Juice Shop)
		`RouterModule.forRoot(routes, { useHash: true })`,             // Angular
		`{provide: LocationStrategy, useClass: HashLocationStrategy}`, // Angular provider
		`provideRouter(routes, withHashLocation())`,                   // Angular standalone
		`createRouter({history: createWebHashHistory(), routes})`,     // Vue Router 4
		`new VueRouter({mode: 'hash', routes})`,                       // Vue Router 3
		`const router = createHashRouter([{path: "/", element: x}])`,  // React Router 6.4
		`root.render(React.createElement(HashRouter, null, app))`,     // React, compiled JSX
		`(0,n.jsx)(HashRouter,{children:a})`,                          // React, automatic runtime

	}
	no := []string{
		// Library code: names defined or read, not configured.
		`function createWebHashHistory(base) { base = location.host ? base || location.pathname + location.search : ''; }`,
		`function HashRouter({basename, children, window}) { let historyRef = React.useRef(); if (historyRef.current == null) { historyRef.current = createHashHistory({window, v5Compat: true}); } }`,
		`return options.useHash ? new HashLocationStrategy(platformLocation, baseHref) : new PathLocationStrategy(platformLocation, baseHref);`,
		`function withHashLocation() { const providers = [{provide: LocationStrategy, useClass: e}]; }`,
		`exports.HashRouter = HashRouter; exports.createHashRouter = createHashRouter2;`,
		`useHash?new ta(e,n):new ea(e,n)`,
		`var mode = options.mode || 'hash'; if (mode === 'hash') {}`,
		`createRouter({history: createWebHistory(), routes})`,
		`<BrowserRouter><App/></BrowserRouter>`,
		`warning(!this.props.history, "<HashRouter> ignores the history prop.")`,
	}
	for _, s := range yes {
		if !hashRouting([]byte(s)) {
			t.Errorf("not detected: %s", s)
		}
	}
	for _, s := range no {
		if hashRouting([]byte(s)) {
			t.Errorf("false detection: %s", s)
		}
	}
	u, _ := url.Parse("http://h/")
	if !Analyze([]byte(yes[0]), u, u, Options{}).HashRouting {
		t.Error("Analyze does not report HashRouting")
	}
}
