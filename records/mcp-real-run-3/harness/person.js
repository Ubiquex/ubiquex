// person.js <approval url> <approve|decline> <screenshot prefix>
//
// The person. Opens the link in a real browser, reads the page, ticks the
// destroy box if there is one and presses a button. Scripted: nobody judged
// what was on the page. Prints what the person saw as one JSON line.
const { chromium } = require('playwright');
(async () => {
  const [url, mode, shot] = process.argv.slice(2);
  const browser = await chromium.launch({ args: ['--no-sandbox'] });
  const page = await browser.newPage({ viewport: { width: 900, height: 700 }, deviceScaleFactor: 2 });
  const out = { url, mode };
  try {
    const res = await page.goto(url, { timeout: 20000 });
    out.status = res.status();
    out.page = await page.innerText('body');
    await page.screenshot({ path: shot + '-page.png', fullPage: true });
    const button = page.getByRole('button', { name: mode === 'approve' ? /approve/i : /decline/i });
    out.can = (await button.count()) > 0;
    if (out.can) {
      const box = page.locator('input[name=confirm_destroys]');
      out.destroy_box = (await box.count()) > 0;
      if (out.destroy_box && mode === 'approve') await box.check();
      const [posted] = await Promise.all([page.waitForNavigation({ timeout: 60000 }), button.first().click()]);
      out.after_status = posted.status();
      out.after = await page.innerText('body');
      await page.screenshot({ path: shot + '-after.png', fullPage: true });
    }
  } catch (e) {
    out.error = String(e.message).split('\n')[0];
  }
  console.log(JSON.stringify(out));
  await browser.close();
})();
