import { test, expect } from '@playwright/test';

const open = async (page, w, h) => {
  await page.setViewportSize({ width: w, height: h });
  // Fallback fonts: the layout must hold with Verdana in place of the design fonts.
  await page.addInitScript(() => {
    document.addEventListener('DOMContentLoaded', () => {
      const s = document.createElement('style');
      s.textContent = '*{font-family:Verdana !important}';
      document.head.append(s);
    });
  });
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));
  page.on('console', (m) => m.type() === 'error' && errors.push(m.text()));
  await page.goto('/');
  await expect(page.locator('html')).toHaveAttribute('data-ready', 'yes', { timeout: 60000 });
  return errors;
};

// ink counts canvas pixels that are not transparent.
const ink = (page, id) => page.evaluate((i) => {
  const c = document.getElementById(i), d = c.getContext('2d').getImageData(0, 0, c.width, c.height).data;
  let n = 0;
  for (let k = 3; k < d.length; k += 4) if (d[k] > 0) n++;
  return n;
}, id);

for (const [w, h] of [[375, 812], [1024, 768]]) {
  test(`layout at ${w} pixels with fallback fonts`, async ({ page }) => {
    const errors = await open(page, w, h);
    await expect(page.getByRole('status')).toContainText('Stored notes/harvest.txt');
    const over = await page.evaluate(() => {
      const bad = [];
      if (document.documentElement.scrollWidth > innerWidth) bad.push('page');
      for (const e of document.querySelectorAll('main *, header *')) {
        const r = e.getBoundingClientRect();
        if (r.width && r.right > innerWidth + 1 && !e.closest('.tablewrap') && !e.closest('.grid')) bad.push(e.tagName + '#' + e.id + '.' + e.className);
      }
      return bad;
    });
    expect(over).toEqual([]);
    const clipped = await page.$$eval('button, select', (bs) => bs.filter((b) => b.scrollWidth > b.clientWidth + 1).map((b) => b.textContent));
    expect(clipped).toEqual([]);
    // Every button has its own accessible name (the drive buttons name their drive).
    const names = await page.$$eval('button', (bs) => bs.map((b) => b.getAttribute('aria-label') || b.textContent.trim()));
    expect(names.length).toBeGreaterThan(20);
    expect(names.filter((n, i) => names.indexOf(n) !== i)).toEqual([]);
    expect(await ink(page, 'stone')).toBeGreaterThan(20000);
    expect(await ink(page, 'wheel')).toBeGreaterThan(1000);
    // 4+2 on 8 drives: six sacks for the one object.
    expect(await page.locator('.sack').count()).toBe(6);
    await expect(page.getByRole('table', { name: 'Parity coefficients' }).getByRole('row')).toHaveCount(3);
    await page.screenshot({ path: `../web/dist/shot-${w}.png`, fullPage: true });
    expect(errors).toEqual([]);
  });
}

test('knock out m drives, read back, beyond m fails cleanly, scrub heals', async ({ page }) => {
  const errors = await open(page, 1024, 900);
  const text = await page.getByLabel('Text to store').inputValue();
  const owners = await page.evaluate(() => JSON.parse(gmState()).objects[0].dist);
  // Two of the object's drives out: still readable.
  await page.getByRole('button', { name: `Knock out drive-${owners[0]}` }).click();
  await page.getByRole('button', { name: `Knock out drive-${owners[3]}` }).click();
  await page.getByRole('button', { name: 'Read notes/harvest.txt back' }).click();
  await expect(page.getByRole('status')).toContainText('bytes intact');
  await expect(page.locator('#readout pre')).toHaveText(text);
  // A third: the read fails with an error, not wrong data.
  await page.getByRole('button', { name: `Knock out drive-${owners[1]}` }).click();
  await page.getByRole('button', { name: 'Read notes/harvest.txt back' }).click();
  await expect(page.getByRole('status')).toContainText('failed cleanly');
  await expect(page.locator('#readout pre')).toHaveCount(0);
  // Bring them back, replace one with an empty drive and flip a bit on another.
  for (const d of [owners[0], owners[3], owners[1]]) await page.getByRole('button', { name: `Restore drive-${d}` }).click();
  await page.getByRole('button', { name: `Replace drive-${owners[2]} with an empty drive` }).click();
  await page.getByRole('button', { name: `Flip a bit on drive-${owners[4]}` }).click();
  await expect(page.getByRole('status')).toContainText('Flipped one bit');
  await expect(page.locator('.sack.lost')).toHaveCount(1);
  await page.getByRole('button', { name: 'Scrub and heal' }).click();
  await expect(page.getByRole('status')).toContainText(/2 shards rebuilt|1 shard rebuilt/);
  await expect(page.locator('.sack.lost')).toHaveCount(0);
  await expect(page.locator('.sack.rot')).toHaveCount(0);
  await expect(page.locator('.cell.bad')).toHaveCount(0);
  await page.getByRole('button', { name: 'Read notes/harvest.txt back' }).click();
  await expect(page.locator('#readout pre')).toHaveText(text);
  expect(errors).toEqual([]);
});

test('changing k and m rebuilds the mill with the new shape', async ({ page }) => {
  await open(page, 1024, 800);
  await page.getByRole('combobox', { name: 'Data shards k' }).selectOption('6');
  await page.getByRole('combobox', { name: 'Parity shards m' }).selectOption('3');
  await expect(page.getByRole('status')).toContainText('6+3');
  await page.getByRole('button', { name: 'Grind and store the text' }).click();
  await expect(page.locator('.sack')).toHaveCount(9);
  await expect(page.locator('.sack.parity')).toHaveCount(3);
  await expect(page.getByRole('table', { name: 'Parity coefficients' }).getByRole('row')).toHaveCount(4);
});
