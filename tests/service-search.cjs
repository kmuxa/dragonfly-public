// Run against a disposable authenticated preview with Playwright installed.
// SEARCH_TEST_ORIGIN, SEARCH_TEST_USER and SEARCH_TEST_PASSWORD configure access. It expects the
// example inventory, with DEPLOY_LIVE_EXAMPLE_URL and DEPLOY_STAGING_EXAMPLE_URL set on the preview.
const assert = require('node:assert/strict');
const { chromium } = require('playwright');
const origin = process.env.SEARCH_TEST_ORIGIN || 'http://127.0.0.1:8003';

(async () => {
  const browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH });
  const checks = [];
  const errors = [];
  try {
    const context = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
    if (process.env.SEARCH_TEST_USER) {
      const login = await context.request.post(`${origin}/api/authenticate`, {
        data: { username: process.env.SEARCH_TEST_USER, password: process.env.SEARCH_TEST_PASSWORD },
      });
      assert.equal(login.status(), 200, 'Preview login');
    }
    await context.addInitScript(() => {
      window.dfTestTimers = [];
      window.dfTestOffset = 0;
      const now = Date.now;
      Date.now = () => now() + window.dfTestOffset;
      const interval = window.setInterval;
      window.setInterval = (fn, ms, ...args) => {
        if ([60_000, 300_000].includes(ms)) window.dfTestTimers.push({ fn, ms });
        return interval(fn, ms, ...args);
      };
    });
    const content = {};
    for (const slug of ['apps', 'platforms']) {
      // The first answers say the page is still being measured.
      for (let tries = 0; tries < 20; tries++) {
        const response = await context.request.get(`${origin}/api/pages/${slug}/content/`);
        assert.equal(response.status(), 200);
        content[slug] = await response.text();
        if (!content[slug].includes('data-df-refreshing')) break;
        await new Promise((resolve) => setTimeout(resolve, 1_000));
      }
    }
    const page = await context.newPage();
    page.on('pageerror', (error) => errors.push(error.message));
    const query = page.locator('#df-service-query');
    const options = page.locator('#df-service-results [role=option]');
    const searchStatus = page.locator('#df-service-search-status');
    async function visit(slug, hash = '') {
      await page.goto(`${origin}/${slug}${hash}`);
      await query.waitFor();
      await page.waitForSelector('.content-ready');
    }
    async function search(value) {
      await query.fill(value);
      await page.waitForFunction(() => document.querySelector('#df-service-results').getAttribute('aria-busy') === 'false');
    }

    await visit('home');
    let requests = 0;
    let release;
    const gate = new Promise((resolve) => { release = resolve; });
    await page.route('**/api/pages/*/content/', async (route) => {
      requests++;
      const slug = new URL(route.request().url()).pathname.split('/')[3];
      if (slug === 'apps') await gate;
      await route.fulfill({ status: 200, contentType: 'text/html', body: content[slug] });
    });
    await query.fill('   ');
    assert.equal(requests, 0, 'Empty input does not load other pages');
    assert.equal(await query.getAttribute('aria-expanded'), 'false');
    await query.fill('mongo');
    await page.waitForFunction(() => document.querySelector('#df-service-search-status').textContent.includes('Loading'));
    await options.first().waitFor();
    assert((await searchStatus.innerText()).includes('Loading'), 'Available results during loading');
    release();
    await page.waitForFunction(() => document.querySelector('#df-service-results').getAttribute('aria-busy') === 'false');
    assert.equal(await options.count(), 5, 'Duplicate MongoDB cards retain environment and parent context');
    await search('STAGING mongo WORKER');
    assert.equal(await options.count(), 1, 'Case-insensitive AND matching on parent and environment');
    assert((await options.innerText()).includes('Apps · Staging'));
    await search('unmatched-service');
    assert.equal(await options.count(), 0);
    assert((await searchStatus.innerText()).includes('No matching'));
    await search('worker');
    assert.match(await options.first().locator('strong').innerText(), /worker/i, 'Names rank before parent context');
    await search('apps');
    assert((await options.count()) > 20);
    assert(await page.locator('#df-service-results').evaluate((el) => el.scrollHeight > el.clientHeight));
    assert.equal(requests, 2, 'The index is cached in memory');
    await search('mongo');
    await query.press('ArrowUp');
    assert.equal(await options.last().getAttribute('aria-selected'), 'true');
    await query.press('ArrowDown');
    assert.equal(await options.first().getAttribute('aria-selected'), 'true');
    await query.press('Escape');
    assert.equal(await query.getAttribute('aria-expanded'), 'false');
    await search('STAGING mongo WORKER');
    await page.unroute('**/api/pages/*/content/');
    await query.press('ArrowDown');
    await query.press('Enter');
    await page.waitForURL('**/apps#df-service-staging-worker-mongo');
    await page.waitForSelector('#df-service-staging-worker-mongo.df-search-target');
    checks.push('Lazy loading, partial results, cached index, all-word matching, ranking, duplicates, scrollable results and keyboard selection');

    for (const [slug, id] of [['apps', 'df-service-staging-worker-mongo'], ['platforms', 'df-media-stremio']]) {
      await visit(slug, `#${id}`);
      await page.waitForSelector(`#${id}.df-search-target`);
      assert(await page.locator(`#${id}`).evaluate((el) => {
        const rect = el.getBoundingClientRect();
        return rect.top >= 0 && rect.top < innerHeight;
      }), 'Deep link scrolls to the card after asynchronous page loading');
      const ids = await page.locator('[data-df-search]').evaluateAll((els) => els.map((el) => el.id));
      assert.equal(new Set(ids).size, ids.length, 'Every card has a unique anchor');
      await search('mongo');
      await query.press('ArrowDown');
      const selected = await query.getAttribute('aria-activedescendant');
      const count = await options.count();
      const ms = slug === 'apps' ? 60_000 : 300_000;
      await page.evaluate(async (ms) => {
        window.dfTestOffset += ms + 1000;
        await window.dfTestTimers.find((timer) => timer.ms === ms).fn();
      }, ms);
      assert.equal(await query.inputValue(), 'mongo');
      assert.equal(await query.getAttribute('aria-activedescendant'), selected);
      assert.equal(await options.count(), count);
      assert.equal(await page.locator('.df-search-target').getAttribute('id'), id);
      assert.deepEqual(await page.locator('[data-df-search]').evaluateAll((els) => els.map((el) => el.id)), ids);
      checks.push(`${slug}: deep link, unique anchors and monitoring refresh preserves input, selection, results and highlight`);
    }
    await visit('apps');
    assert.equal(await page.locator('.df-tally-link').first().getAttribute('href'), '/gatus/');
    for (const env of ['live', 'staging']) {
      // Set DEPLOY_<ENV>_EXAMPLE_URL on the preview: example rows have no URL until configured.
      assert.equal(await page.locator(`#df-service-${env}-example .df-acts a:last-of-type`).getAttribute('href'), `/gatus/endpoints/${env}_example`);
    }
    assert.deepEqual(await page.locator('.widget-group-title').allTextContents(), ['Live', 'Staging', 'Dev']);
    // The backend app with its dependencies is headed by its own name; the rest are Standalone.
    assert.deepEqual(await page.locator('.widget-group-content').first().locator('.df-heading').allTextContents(), ['Websites', 'Example API', 'Standalone']);
    assert.equal(await page.locator('.df-environment').count(), 3);
    const sites = await page.locator('.widget-group-content').first().locator('.df-group').first().locator('.df-site').evaluateAll((els) => els.map((el) => el.dataset.name));
    assert(sites.length > 1);
    assert.deepEqual(sites, [...sites].sort((a, b) => a.toLowerCase().localeCompare(b.toLowerCase())), 'Websites are A to Z');
    assert.equal(await page.locator('[id^="df-service-others-dragonfly-mirrors_"]').count(), 0, 'No Dragonfly mirrors under Dev');
    assert.equal(await page.locator('.widget-group-title-current').textContent(), 'Live');
    const devNames = await page.locator('.df-group:first-of-type > .df-cards:first-of-type > .df-app[id^="df-service-others-"]').evaluateAll((els) => els.map((el) => el.dataset.name));
    assert.deepEqual(devNames, [...devNames].sort((a, b) => a.toLowerCase().localeCompare(b.toLowerCase())), 'Dev cards are A to Z');
    if (devNames.length) {
      await search(`dev ${devNames[0]}`);
      assert((await options.count()) >= 1);
      assert.match(await options.first().innerText(), /Apps · Dev · /);
      await options.first().click();
      await page.waitForSelector('.df-search-target');
      assert.equal(await page.locator('.widget-group-title-current').textContent(), 'Dev', 'Search opens the Dev tab');
      assert(await page.locator('.df-search-target').isVisible());
      const devID = await page.locator('.df-search-target').getAttribute('id');
      await page.evaluate(async () => {
        window.dfTestOffset += 61_000;
        await window.dfTestTimers.find((timer) => timer.ms === 60_000).fn();
      });
      assert.equal(await page.locator('.widget-group-title-current').textContent(), 'Dev', 'Refresh keeps the selected tab');
      assert.equal(await page.locator('.df-environment').count(), 3);
      assert(await page.locator(`#${devID}`).isVisible());
    }
    await search('platforms stremio media');
    assert((await options.count()) >= 1);
    assert.equal(await options.first().locator('strong').innerText(), 'Stremio', 'Title ranks ahead of descriptions');
    await options.first().click();
    await page.waitForURL('**/platforms#df-media-stremio');
    await page.waitForSelector('#df-media-stremio.df-search-target');
    checks.push('Media click navigation, environment-specific Status actions, Live/Staging/Dev tabs, backend headings, A-to-Z websites and Dev cards, search into Dev and tab-preserving refresh');

    const partialServices = await page.evaluate((html) => {
      const doc = new DOMParser().parseFromString(html, 'text/html');
      doc.querySelector('.df-provider-section').remove();
      return doc.body.innerHTML;
    }, content.platforms);
    for (const failure of ['http', 'network', 'login', 'partial']) {
      await visit('home');
      let failed = true;
      await page.route('**/api/pages/platforms/content/', async (route) => {
        if (!failed) return route.fulfill({ status: 200, contentType: 'text/html', body: content.platforms });
        if (failure === 'network') return route.abort('failed');
        const body = failure === 'login' ? '<form>Sign in</form>' : failure === 'partial' ? partialServices : 'Unavailable';
        await route.fulfill({ status: failure === 'http' ? 503 : 200, contentType: 'text/html', body });
      });
      await search('mongo');
      assert((await options.count()) >= 4, 'Successful page cards survive the other page failure');
      // Home may be listed too: a preview without internet has widgets that can't load.
      assert.match(await searchStatus.innerText(), /Unavailable: .*Platforms/);
      failed = false;
      await page.locator('.df-search-retry').click();
      await page.waitForFunction(() => !document.querySelector('#df-service-search-status').textContent.includes('Platforms') && document.querySelector('#df-service-results').getAttribute('aria-busy') === 'false');
      assert.equal(await options.count(), 5);
      await page.unroute('**/api/pages/platforms/content/');
    }
    assert.deepEqual(errors, []);
    checks.push('HTTP/network/login/partial-page failures identify the unavailable page, retain results and recover on retry; no browser script errors');
    console.log(checks.join('\n'));
  } finally {
    await browser.close();
  }
})().catch((error) => { console.error(error); process.exitCode = 1; });
