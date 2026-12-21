// Run with Playwright in an isolated Chromium profile. Supply a site bearer on stdin.
const { parseArgs } = require('node:util');
const { readFile } = require('node:fs/promises');

// The operator-controlled local file selects the only origin eligible for the bearer.
function validOrigin(value) {
  if (typeof value !== 'string') return false;
  const url = new URL(value);
  if (url.origin !== value) return false;
  return url.protocol === 'https:' || (url.protocol === 'http:' &&
    ['localhost', '127.0.0.1', '[::1]'].includes(url.hostname));
}

async function loadProfile(file, name) {
  if (!file || !name || !/^[a-zA-Z0-9][a-zA-Z0-9_.-]*$/.test(name)) throw new Error('invalid profile');
  const profiles = JSON.parse(await readFile(file, 'utf8'));
  if (!profiles || Array.isArray(profiles) || !Object.hasOwn(profiles, name)) throw new Error('unknown profile');
  const profile = profiles[name];
  if (!profile || Object.keys(profile).some((key) => !['site', 'api', 'query', 'path'].includes(key)) ||
      !validOrigin(profile.site) || !validOrigin(profile.api) ||
      typeof profile.query !== 'string' || !profile.query.trim() ||
      (Object.hasOwn(profile, 'path') && profile.path !== '/')) {
    throw new Error('invalid browser profile');
  }
  return profile;
}

const resultLink = '#semantic-search-results .semantic-result a';
const timeout = 12000;

async function checkBrowser(context, profile, token) {
  const page = await context.newPage();
  let stage = 'search-page';
  try {
    // Intercept popups as well as the tab. Check redirects before Chromium
    // follows them and never attach the site credential to the API.
    await context.routeWebSocket('**/*', (socket) => socket.close());
    await context.route('**/*', async (route) => {
      const request = route.request();
      const url = new URL(request.url());
      const site = url.origin === profile.site && !/^\/(?:api|mcp)(?:\/|$)/i.test(url.pathname);
      const api = url.origin === profile.api && url.pathname === '/api/search';
      if ((!site && !api) || url.username || url.password || !['GET', 'OPTIONS'].includes(request.method())) {
        return route.abort();
      }
      let response;
      try {
        const headers = { ...request.headers() };
        delete headers.authorization;
        if (site && token && request.method() === 'GET') {
          headers.authorization = 'Bearer ' + token;
        }
        response = await route.fetch({ headers, maxRedirects: 0, timeout });
        if (response.status() >= 300 && response.status() < 400) {
          return await route.abort();
        }
        await route.fulfill({ response });
      } catch {
        await route.abort().catch(() => {});
      } finally {
        await response?.dispose().catch(() => {});
      }
    });
    const search = new URL('/search.html', profile.site);
    search.searchParams.set('q', profile.query);
    const ready = page.waitForResponse((response) => {
      const url = new URL(response.url());
      return url.origin === profile.api && url.pathname === '/api/search' && response.request().method() === 'GET' &&
        url.searchParams.get('q') === profile.query;
    }, { timeout });
    const [searchPage, searchAPI] = await Promise.all([
      page.goto(search.href, { waitUntil: 'domcontentloaded', timeout }),
      ready,
    ]);
    if (searchPage?.status() !== 200 || new URL(page.url()).origin !== profile.site) {
      throw new Error('search page unavailable');
    }
    stage = 'search-api';
    if (searchAPI.status() !== 200) {
      throw new Error('search API unavailable');
    }
    stage = 'result-link';
    const { results } = await searchAPI.json();
    const match = results.find((row) => profile.path ? row.path === '.' : Boolean(row.path));
    if (!match || typeof match.path !== 'string' ||
        (match.path !== '.' && match.path.split('/').some((segment) =>
          !segment || segment === '.' || segment === '..' || /[\\%?#]/.test(segment)))) {
      throw new Error('missing publication path');
    }
    const href = new URL(match.path === '.' ? '/' : '/' + match.path + '/', profile.site);
    const links = page.locator(resultLink);
    await links.first().waitFor({ state: 'visible', timeout });
    const index = await links.evaluateAll((items, target) =>
      items.findIndex((item) => item.href === target), href.href);
    if (index < 0) {
      throw new Error('unexpected published link');
    }
    const first = links.nth(index);
    stage = 'published-result';
    const [article] = await Promise.all([
      page.waitForNavigation({ waitUntil: 'domcontentloaded', timeout }),
      first.click({ timeout }),
    ]);
    stage = 'article-response';
    if (article && article.status() !== 200) {
      return `${stage}-http-${article.status()}`;
    }
    const published = new URL(page.url());
    const canonicalPath = href.pathname.endsWith('/') ? href.pathname : href.pathname + '/';
    const contentType = article?.headers()['content-type'] ?? '';
    if (article?.status() !== 200 || published.origin !== href.origin ||
        ![href.pathname, canonicalPath].includes(published.pathname) ||
        published.search !== href.search || published.hash !== href.hash || !/^text\/html(?:;|$)/i.test(contentType)) {
      throw new Error('published article unavailable');
    }
    stage = 'article-content';
    await page.locator('[role="main"] h1').first().waitFor({ state: 'visible', timeout });
    return 'ok';
  } catch {
    // Navigation errors can contain redirect targets, OAuth state or page text.
    return stage;
  } finally {
    await page.close().catch(() => {});
  }
}

async function main() {
  let args;
  let profile;
  try {
    args = parseArgs({ options: {
      profile: { type: 'string' },
      'profiles-file': { type: 'string' },
    } }).values;
    profile = await loadProfile(args['profiles-file'] ?? process.env.MCP_BROWSER_SMOKE_PROFILES_FILE, args.profile);
  } catch {
    return usage();
  }
  if (process.stdin.isTTY) {
    return usage();
  }
  let browser;
  try {
    const { chromium } = require('playwright');
    let token = '';
    for await (const chunk of process.stdin) {
      token += chunk;
      if (token.length > 16386) return usage();
    }
    token = token.trim();
    if (!/^[A-Za-z0-9_.-]{16,16384}$/.test(token)) {
      return usage();
    }
    browser = await chromium.launch({ executablePath: process.env.CHROME_PATH, headless: true, timeout });
    const context = await browser.newContext({ serviceWorkers: 'block' });
    const result = await checkBrowser(context, profile, token);
    await context.close();
    if (result === 'ok') {
      console.log(`OK profile=${args.profile} check=browser-search-navigation`);
      return 0;
    }
    console.error(`FAIL profile=${args.profile} check=browser-search-navigation stage=${result}`);
    return 1;
  } catch {
    console.error('FAIL check=browser-connection');
    return 1;
  } finally {
    await browser?.close().catch(() => {});
  }
}

function usage() {
  console.error('Usage: node scripts/smoke-browser.cjs --profiles-file TRUSTED_LOCAL_JSON --profile NAME < site-token');
  return 2;
}

if (require.main === module) {
  const deadline = setTimeout(() => {
    console.error('FAIL check=browser-search-navigation reason=deadline');
    process.exit(1);
  }, 55000);
  main().then((status) => { process.exitCode = status; }).finally(() => clearTimeout(deadline));
}

module.exports = { checkBrowser };
