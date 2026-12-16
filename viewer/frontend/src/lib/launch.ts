/**
 * The launch: what the document shows before the bundle has run, and how the app takes over.
 *
 * `Document.tsx` carries the launch as plain markup (`#launch`): the column, the bar's place and
 * one skeleton of each shape, none of them shown. `launchScript` is the in-page script that
 * stands before that markup: it reads the address, finds the route it is and names that route's
 * skeleton on the root (`data-skeleton`), and a rule in `styles/index.css` shows the one named.
 * So the first paint is the page's frame and its skeleton, and it waits for the stylesheet and
 * one small script, never for the bundle (`docs/principles.md`, 1.1).
 *
 * `adoptLaunch` takes the launch away once the app's own shell is in the document.
 */

/** A route's pattern and the skeleton its page names (`''` for none). */
export type LaunchRoute = readonly [pattern: string, skeleton: string];

/**
 * How well a route's pattern fits an address: -1 for not at all, else higher for a closer fit
 * (a literal segment over a parameter, a parameter over a catch-all). ES5 source, because it
 * runs in the document before anything is compiled for it; `launch.test.ts` evaluates it.
 */
export const FIT_JS = `function(w,p){w=w.split('/').filter(Boolean);p=p.split('/').filter(Boolean);var s=0,i,g,h;for(i=0;i<w.length;i++){g=w[i];h=p[i];if(g.charAt(0)==='*')return s-.5;if(g.charAt(0)===':'){if(h===void 0){if(g.slice(-1)!=='?')return -1}else s+=g.slice(-1)==='?'?1:2}else if(g===h)s+=3;else return -1}return p.length>w.length?-1:s}`;

/**
 * The in-page script: names the address's skeleton on the root. `routes` is every page's pattern
 * with its skeleton (all of them, so a page with none wins over a catch-all with one); `base` is
 * the router's, with no trailing slash.
 */
export const launchScript = (routes: readonly LaunchRoute[], base: string): string =>
  `(function(){try{var f=${FIT_JS},t=${JSON.stringify(routes)},b=${JSON.stringify(base)},p=location.pathname,k='',n=-1,i,s;if(b&&p.indexOf(b)===0)p=p.slice(b.length)||'/';for(i=0;i<t.length;i++){s=f(t[i][0],p);if(s>n){n=s;k=t[i][1]}}if(k)document.documentElement.setAttribute('data-skeleton',k)}catch(e){}})();`;

/**
 * Take the launch away when the app's shell (the element that carries `data-stage`) is in the
 * body. Called once, from the app's root. An observer and not a timer: its callback runs before
 * the frame that would show both.
 *
 *     adoptLaunch();
 */
export function adoptLaunch(): void {
  if (typeof document === 'undefined') return;
  const launch = document.getElementById('launch');
  if (!launch) return;
  const leave = (): void => {
    if (!document.querySelector('[data-stage]')) return;
    watch.disconnect();
    launch.remove();
  };
  const watch = new MutationObserver(leave);
  watch.observe(document.body, { childList: true, subtree: true });
  leave();
}
