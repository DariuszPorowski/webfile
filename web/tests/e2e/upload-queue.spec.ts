import { expect, test } from '@playwright/test'
import { featureFixture } from './feature-fixture'

for (const reload of [false, true]) {
  test(`upload batch registers waiting tasks and ${reload ? 'recovers after reload' : 'continues after failure and queued cancellation across navigation'}`, async ({ page }) => {
    const fixture = await featureFixture(page, 'upload-queue')
    let release = () => {}
    const hold = new Promise<void>(resolve => { release = resolve })
    let stalled = 0
    await page.route('**/api/fs/uploads/chunk?**', async route => {
      if (new URL(route.request().url()).searchParams.get('offset') === String(8 * 1024 * 1024)) {
        stalled++
        await hold
        if (!reload) {
          await route.fulfill({ status: 500, contentType: 'text/html', body: 'Proxy upload failure' })
          return
        }
      }
      await route.continue().catch(() => {})
    })
    await page.goto(`/#path=${encodeURIComponent(fixture.path)}`)
    // Three stalled large files occupy every concurrent upload slot.
    const large = ['first.bin', 'first-2.bin', 'first-3.bin']
    await page.locator('input[type=file]').setInputFiles([
      ...large.map(name => ({ name, mimeType: 'application/octet-stream', buffer: Buffer.alloc(9 * 1024 * 1024, 1) })),
      { name: 'second.txt', mimeType: 'text/plain', buffer: Buffer.from('second') },
      { name: 'third.txt', mimeType: 'text/plain', buffer: Buffer.from('third') },
    ])
    await expect.poll(() => stalled).toBe(large.length)
    await page.getByRole('button', { name: 'Open tasks', exact: true }).click()
    const drawer = page.getByRole('complementary')
    const second = drawer.getByRole('article').filter({ hasText: 'Upload second.txt' }).filter({ hasText: fixture.path })
    const third = drawer.getByRole('article').filter({ hasText: 'Upload third.txt' }).filter({ hasText: fixture.path })
    await expect(second).toHaveAttribute('data-task-state', 'queued')
    await expect(third).toHaveAttribute('data-task-state', 'queued')
    await expect(second.getByText('Waiting to upload', { exact: true })).toBeVisible()
    await expect(second.getByRole('button', { name: /Move .* up/ })).toHaveCount(0)
    if (reload) {
      await page.reload()
      release()
      await page.getByRole('button', { name: 'Open tasks', exact: true }).click()
      await expect(second.locator('[data-task-status]')).toHaveText('failed', { timeout: 12000 })
      await expect(third.locator('[data-task-status]')).toHaveText('failed')
      expect(await fixture.exists(`${fixture.path}/second.txt`)).toBe(false)
    } else {
      // A second batch joins the same transfer queue, retaining its destination.
      await drawer.getByRole('button', { name: 'Close', exact: true }).click()
      await expect(drawer).not.toBeVisible()
      const chooserPromise = page.waitForEvent('filechooser')
      await page.getByRole('button', { name: 'Upload', exact: true }).click()
      const chooser = await chooserPromise
      await chooser.setFiles({ name: 'fourth.txt', mimeType: 'text/plain', buffer: Buffer.from('fourth') })
      await page.getByRole('button', { name: 'Open tasks', exact: true }).click()
      const fourth = drawer.getByRole('article').filter({ hasText: 'Upload fourth.txt' }).filter({ hasText: fixture.path })
      await expect(fourth).toHaveAttribute('data-task-state', 'queued')
      await drawer.getByRole('button', { name: 'Close', exact: true }).click()
      await page.getByRole('button', { name: 'Files', exact: true }).click()
      await page.getByRole('button', { name: 'Open tasks', exact: true }).click()
      let cancellationHTTPRequests = 0
      await page.route('**/api/fs/operations/cancel', route => {
        cancellationHTTPRequests++
        return route.fulfill({ status: 503, json: { error: 'HTTP control unavailable during upload' } })
      })
      await third.getByRole('button', { name: 'Cancel', exact: true }).click()
      const confirmation = page.getByRole('alertdialog')
      await confirmation.getByRole('button', { name: 'Cancel task', exact: true }).click()
      await expect(confirmation).toBeHidden()
      await expect(third.locator('[data-task-status]')).toHaveText('cancelled')
      expect(cancellationHTTPRequests).toBe(0)
      release()
      await expect(second.locator('[data-task-status]')).toHaveText('completed', { timeout: 15000 })
      await expect(fourth.locator('[data-task-status]')).toHaveText('completed')
      for (const name of large) {
        const stalledUpload = drawer.getByRole('article').filter({ hasText: `Upload ${name}` }).filter({ hasText: fixture.path })
        await expect(stalledUpload.locator('[data-task-status]')).toHaveText('failed')
      }
      expect(await fixture.read(`${fixture.path}/second.txt`)).toBe('second')
      expect(await fixture.read(`${fixture.path}/fourth.txt`)).toBe('fourth')
      expect(await fixture.exists(`${fixture.path}/third.txt`)).toBe(false)
    }
  })
}
