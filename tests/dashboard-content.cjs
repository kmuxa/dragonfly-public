// Deterministic content/navigation fixtures on the real authenticated Glance UI.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { chromium } = require('playwright');
const origin = process.env.SEARCH_TEST_ORIGIN || 'http://127.0.0.1:8003';

(async () => {
  const browser = await chromium.launch({ executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH });
  try {
    const context = await browser.newContext({ viewport: { width: 1280, height: 1000 } });
    assert.equal((await context.request.get(`${origin}/api/home/snapshots`)).status(), 401, 'Second lock protects snapshots');
    assert.equal((await context.request.post(`${origin}/api/authenticate`, {
      data: { username: process.env.SEARCH_TEST_USER, password: process.env.SEARCH_TEST_PASSWORD },
    })).status(), 200);
    assert.equal((await context.request.get(`${origin}/api/home/snapshots`)).status(), 200);
    await context.addInitScript(() => {
      window.dfTestTimers = [];
      window.dfTestOffset = 0;
      const now = Date.now;
      Date.now = () => now() + window.dfTestOffset;
      const interval = setInterval;
      window.setInterval = (fn, ms, ...args) => {
        if (ms === 300_000) window.dfTestTimers.push(fn);
        return interval(fn, ms, ...args);
      };
    });
    let page = await context.newPage();
    const errors = [];
    page.on('pageerror', (error) => errors.push(error.message));
    // Reuse rendered monitoring snapshots during the layout matrix rather than
    // refetching external provider status for every viewport/theme combination.
    for (const slug of ['apps', 'platforms']) {
      let response = await context.request.get(`${origin}/api/pages/${slug}/content/`);
      if (response.status() !== 200) response = await context.request.get(`${origin}/api/pages/${slug}/content/`);
      assert.equal(response.status(), 200);
      const content = await response.text();
      await context.route(`**/api/pages/${slug}/content/`, (route) => route.fulfill({ status: 200, contentType: 'text/html', body: content }));
    }
    const homeResponse = await context.request.get(`${origin}/api/pages/home/content/`);
    assert.equal(homeResponse.status(), 200);
    const home = await page.evaluate((html) => {
      const doc = new DOMParser().parseFromString(html, 'text/html');
      const widget = (name) => [...doc.querySelectorAll('.widget')].find((node) => (node.querySelector(':scope > .widget-header h2')?.textContent || doc.getElementById(node.closest('[role=tabpanel]')?.getAttribute('aria-labelledby'))?.textContent)?.trim() === name);
      const code = widget('Code');
      code.querySelector('.widget-content').innerHTML = `<ul class="list collapsible-container" data-collapse-after="6">${Array.from({ length: 8 }, (_, i) => `<li><a href="https://example.org/articles/${i}">${i === 7 ? 'Needle compiler article' : 'Compiler article ' + i}</a><p class="rss-detailed-description">${i === 7 ? 'Descriptiononly keyword' : 'Loaded summary'}</p></li>`).join('')}</ul>`;
      const video = [...doc.querySelectorAll('.widget-type-videos')][1];
      video.querySelector('.widget-content').innerHTML = '<div class="carousel-container"><div class="cards-horizontal carousel-items-container"><div class="card widget-content-frame"><a href="https://www.youtube.com/watch?v=fixture">Needle video</a><p>Unique channel</p></div></div></div>';
      widget('My events').querySelector('.widget-content').innerHTML = '<ul class="list"><li class="df-event"><p class="color-highlight">Needle event</p><p>Accra conference</p></li></ul>';
      widget('Remote jobs').querySelector('.widget-content').innerHTML = '<ul class="list"><li><a href="https://example.org/job">Needle job</a><p>Unique employer</p></li></ul>';
      doc.querySelector('[data-df-snapshot=todo]').innerHTML = `<ul class="list collapsible-container" data-collapse-after="6">${Array.from({ length: 8 }, (_, i) => `<li class="df-task df-task-p4" data-df-key="fixture${i}"><a href="https://app.todoist.com/app/task/fixture${i}">${i === 7 ? 'Needle task' : 'Task ' + i}</a><p>Due 2026-12-01</p></li>`).join('')}</ul><p class="df-home-refresh-status"></p>`;
      doc.querySelector('[data-df-snapshot=gse]').innerHTML = '<ul class="list"><li class="df-quote"><a class="color-highlight" href="https://example.org/GCB">GCB</a><span class="df-quote-price">10.00</span></li></ul><p class="df-home-refresh-status"></p>';
      return doc.body.innerHTML;
    }, await homeResponse.text());
    await context.route('**/api/pages/home/content/', (route) => route.fulfill({ status: 200, contentType: 'text/html', body: home }));
    let query = page.locator('#df-service-query');
    let options = page.locator('#df-service-results [role=option]');
    async function visit(slug, hash = '') {
      await page.goto(`${origin}/${slug}${hash}`);
      try { await page.waitForSelector('body.page-columns-transitioned', { state: 'attached' }); } catch (error) { console.error('Failed visit', slug, await page.url(), errors, (await page.content()).slice(-900)); throw error; }
    }
    async function search(value) {
      await query.fill(value);
      await page.waitForFunction(() => document.querySelector('#df-service-results').getAttribute('aria-busy') === 'false');
    }
    await visit('home');
    await search('descriptiononly');
    assert.equal(await options.count(), 1, 'Loaded descriptions are indexed');
    assert.match(await options.innerText(), /Home · Code · Article/);
    await options.first().click();
    const articleID = await page.locator('.df-search-target').getAttribute('id');
    assert.match(await page.locator('.df-search-target').innerText(), /Needle compiler article\s+Descriptiononly keyword/);
    assert.equal(await page.locator('.widget-group-title-current').first().textContent(), 'Code');
    assert(await page.locator('.df-search-target').evaluate((node) => node.closest('.collapsible-container').classList.contains('container-expanded')));
    assert(await page.locator('.df-search-target').isVisible(), 'Inactive tab and collapsed article revealed');
    await visit('platforms');
    await search('needle compiler');
    await query.press('ArrowDown');
    await query.press('Enter');
    await page.waitForURL(`**/home#${articleID}`);
    await page.waitForSelector('.df-search-target');
    assert(await page.locator('.df-search-target').isVisible(), 'Cross-page content anchor is stable');
    for (const [text, type] of [['unique channel', 'Video'], ['needle task', 'Task'], ['accra conference', 'Event'], ['unique employer', 'Job']]) {
      await search(text);
      assert.equal(await options.count(), 1, text);
      assert((await options.innerText()).includes(type));
      await options.first().click();
      assert(await page.locator('.df-search-target').isVisible(), text);
    }
    // A previous content hash must not pull the user back into its tab on refresh.
    await search('needle compiler');
    await options.first().click();
    await page.locator('.widget-group-title').filter({ hasText: /^AI$/ }).first().click();
    await search('needle');
    await query.press('ArrowDown');
    const selected = await query.getAttribute('aria-activedescendant');
    const currentTab = await page.locator('.widget-group-title-current').allTextContents();
    const taskID = await page.locator('.df-task').last().getAttribute('id');
    const measuredAt = '2026-10-09T12:00:00Z';
    const snapshots = {
      todo: { items: Array.from({ length: 8 }, (_, i) => ({ id: `fixture${i}`, content: i === 7 ? 'Needle task' : `Task ${i}`, priority: 4, due: { date: '2026-12-01' } })), state: 'ready', measuredAt, stale: false },
      gse: { items: [{ name: 'GCB', price: 10, change: 1, volume: 100 }], state: 'unavailable', measuredAt, stale: true, notice: 'GSE unavailable · Kwayisi timed out.' },
    };
    let requests = 0;
    await page.route('**/api/home/snapshots', (route) => { requests++; return route.fulfill({ status: 200, json: snapshots }); });
    await page.evaluate(async () => { window.dfTestOffset += 301_000; await window.dfTestTimers[0](); });
    assert.equal(requests, 1);
    assert.equal(await query.inputValue(), 'needle');
    assert.equal(await query.getAttribute('aria-activedescendant'), selected);
    assert.deepEqual(await page.locator('.widget-group-title-current').allTextContents(), currentTab);
    assert.equal(await page.locator('.df-task').last().getAttribute('id'), taskID);
    assert.match(await page.locator('[data-df-snapshot=gse]').innerText(), /Stale.*previous quotes/s);
    assert.match(await page.locator('[data-df-snapshot=gse]').innerText(), /GCB/);
    await page.route('**/api/home/snapshots', (route) => route.fulfill({ status: 503, body: 'Unavailable' }));
    await page.evaluate(async () => { window.dfTestOffset += 301_000; await window.dfTestTimers[0](); });
    assert.equal(await page.locator('.df-task').count(), 8, 'Failed refresh retains tasks');
    assert.match(await page.locator('.df-home-refresh-status').first().innerText(), /Refresh unavailable/);
    await page.evaluate(async () => {
      Object.defineProperty(document, 'hidden', { configurable: true, value: true });
      window.dfTestOffset += 301_000; await window.dfTestTimers[0]();
    });
    assert.equal(requests, 1, 'Hidden Home skips refresh');
    console.log('Content descriptions, channels, tasks/jobs/events, inactive tabs, collapsed items, cross-page anchors, selective refresh/failure/visibility preservation passed');

    // Wolf, Midnight, Aurora, Dusk, Daylight, Paper; the photo behind each, if any.
    const themes = { default: 'pexels-matej', 'default-dark': 'bg-midnight', aurora: 'bg-aurora', dusk: 'bg-dusk', 'default-light': 'bg-daylight', paper: '' };
    const output = process.env.DASHBOARD_SCREENSHOTS;
    if (output) fs.mkdirSync(output, { recursive: true });
    let combinations = 0;
    // DASHBOARD_THEMES=default,paper checks only those, to run the matrix in parts.
    const chosen = (process.env.DASHBOARD_THEMES || Object.keys(themes).join(',')).split(',');
    for (const [theme, photo] of Object.entries(themes).filter(([key]) => chosen.includes(key))) {
      assert.equal((await context.request.post(`${origin}/api/set-theme/${theme}`)).status(), 200);
      for (const slug of ['home', 'apps', 'platforms']) {
        for (const width of [390, 1440]) {
          // Release page history/renderers between large photo layouts.
          await page.close();
          page = await context.newPage();
          query = page.locator('#df-service-query');
          options = page.locator('#df-service-results [role=option]');
          page.on('pageerror', (error) => errors.push(error.message));
          await page.setViewportSize({ width, height: 1000 });
          console.log('Layout', theme, slug, width);
          await visit(slug);
          assert.equal(await page.locator('html').getAttribute('data-theme'), theme);
          const style = await page.evaluate(() => ({
            overflow: document.documentElement.scrollWidth > innerWidth,
            image: getComputedStyle(document.body, '::before').backgroundImage,
            accent: getComputedStyle(document.documentElement).getPropertyValue('--accent').trim(),
            primary: getComputedStyle(document.documentElement).getPropertyValue('--color-primary').trim(),
            search: document.querySelector('.df-search').getBoundingClientRect().bottom,
            header: document.querySelector('.header').getBoundingClientRect().bottom,
            icons: [...document.querySelectorAll('.df-app > header .df-ic, .df-platform > .df-ic')].filter((icon) => !icon.getAttribute('src') && !icon.textContent).length,
          }));
          assert.equal(style.overflow, false, `${slug}/${theme}/${width}`);
          assert.equal(style.accent, style.primary);
          assert(photo ? style.image.includes(photo) : style.image === 'none', `${theme}: ${style.image}`);
          assert.equal(style.icons, 0, 'Every card has an icon or a letter');
          if (width > 1189) assert(style.search < style.header, 'Search sits in the top bar');
          if (output) await page.screenshot({ path: `${output}/${slug}-${theme}-${width}.png`, animations: 'disabled' });
          combinations++;
        }
      }
    }
    await page.setViewportSize({ width: 390, height: 1000 });
    await visit('home');
    for (const [term, column] of [['needle task', '0'], ['needle video', '1'], ['home gse GCB', '2']]) {
      await search(term);
      assert((await options.count()) > 0, term);
      await options.first().click();
      // The column opens on the hashchange event, which comes after the click.
      await page.waitForSelector(`.mobile-navigation-input[value="${column}"]:checked`, { state: 'attached', timeout: 5000 });
      await page.waitForSelector('.df-search-target');
      assert(await page.locator('.df-search-target').isVisible(), `Phone column opens for ${term}`);
    }
    console.log('Phone task/video/quote targets open the containing column');
    for (const removed of ['sigina', 'teal-city', 'catppuccin-macchiato', 'tucan', 'daylight', 'high-contrast-dark', 'high-contrast-light', 'slate', 'warm-paper', 'transparent', 'frosted']) {
      await context.addCookies([{ name: 'theme', value: removed, url: origin }]);
      await visit('home');
      assert.equal(await page.locator('html').getAttribute('data-theme'), 'default');
      assert((await page.evaluate(() => getComputedStyle(document.body, '::before').backgroundImage)).includes('pexels-matej'));
    }
    assert.deepEqual(errors, []);
    console.log(`${combinations} desktop/mobile page/theme combinations; persisted selections and all removed-theme fallbacks passed`);
  } finally { await browser.close(); }
})().catch((error) => { console.error(error); process.exitCode = 1; });
