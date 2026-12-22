import { flushPromises, mount } from '@vue/test-utils'
import { beforeAll, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Component } from 'vue'
import type { Router } from 'vue-router'

// A fake API, stubbed before the app's modules create the client.
type Reply = { status: number; body?: unknown }
let routes: Record<string, (body: Record<string, unknown>, url: URL) => Reply> = {}

vi.stubGlobal('fetch', async (input: RequestInfo, init?: RequestInit) => {
  const req = input instanceof Request ? input : new Request(input, init)
  const url = new URL(req.url)
  const body = req.method === 'GET' ? {} : ((await req.json().catch(() => ({}))) as Record<string, unknown>)
  const handler = routes[`${req.method} ${url.pathname}`]
  const r = handler ? handler(body, url) : { status: 404, body: { detail: 'not found' } }
  return new Response(r.body === undefined ? null : JSON.stringify(r.body), {
    status: r.status,
    headers: { 'Content-Type': 'application/json' },
  })
})

let router: Router
let DomainsView: Component
let UsersView: Component
let session: (typeof import('@/session'))['session']

beforeAll(async () => {
  router = (await import('@/router')).router
  DomainsView = (await import('@/views/admin/AdminDomainsView.vue')).default
  UsersView = (await import('@/views/admin/AdminUsersView.vue')).default
  session = (await import('@/session')).session
})

interface Row { domain: string; listed: boolean; registered: number; pending: number; added_by?: string; added_at?: string }
let source: string
let items: Row[]

beforeEach(() => {
  session.user = { id: 'u1', email: 'ops@qq.com', role: 'admin', created_at: '2026-11-20T00:00:00Z' } as never
  source = 'managed'
  items = [
    { domain: 'corp.example', listed: false, registered: 3, pending: 1 },
    { domain: 'qq.com', listed: true, registered: 2, pending: 0 },
    { domain: '163.com', listed: true, registered: 0, pending: 0 },
  ]
  routes = {
    'GET /api/v1/auth/session': () => ({ status: 200, body: { user: session.user } }),
    'GET /api/v1/admin/signup-domains': () => ({ status: 200, body: { source, items } }),
  }
})

async function open(view: Component, path: string) {
  await router.push(path)
  await router.isReady()
  const w = mount(view, { global: { plugins: [router] } })
  await flushPromises()
  return w
}

describe('signup domains page', () => {
  it('shows accounts per domain, linking to them', async () => {
    const w = await open(DomainsView, '/admin/domains')
    const [listed, others] = w.findAll('table')
    expect(listed!.text()).toContain('qq.com')
    expect(listed!.text()).not.toContain('corp.example')
    expect(others!.text()).toContain('未登录 1')
    expect(others!.find('a').attributes('href')).toBe('/admin/users?domain=corp.example')
  })

  it('adds a domain, by typing or from the unlisted ones', async () => {
    const sent: unknown[] = []
    routes['POST /api/v1/admin/signup-domains'] = (b) => {
      if (b.domain === 'nope') return { status: 422, body: { detail: '域名格式不正确，应类似 example.com。' } }
      sent.push(b.domain)
      const row = { domain: String(b.domain).replace('@', ''), listed: true, registered: 0, pending: 0, added_by: 'ops@qq.com', added_at: '2026-12-22T00:00:00Z' }
      items = [...items.filter(d => d.domain !== row.domain), row]
      return { status: 201, body: row }
    }
    const w = await open(DomainsView, '/admin/domains')
    await w.find('form input').setValue('nope')
    await w.find('form').trigger('submit')
    await flushPromises()
    expect(w.find('[role=alert]').text()).toContain('域名格式不正确')
    expect((w.find('form input').element as HTMLInputElement).value).toBe('nope')

    await w.find('form input').setValue(' @new.example ')
    await w.find('form').trigger('submit')
    await flushPromises()
    expect(w.find('[role=status]').text()).toContain('已把 new.example 加入名单')
    expect((w.find('form input').element as HTMLInputElement).value).toBe('')

    await w.find('button[aria-label="把 corp.example 加入名单"]').trigger('click')
    await flushPromises()
    expect(sent).toEqual(['@new.example', 'corp.example'])
    expect(w.findAll('table')).toHaveLength(1)
  })

  it('removes a domain on the second click', async () => {
    let removed = 0
    routes['DELETE /api/v1/admin/signup-domains/qq.com'] = () => {
      removed++
      items = items.filter(d => d.domain !== 'qq.com')
      return { status: 204 }
    }
    const w = await open(DomainsView, '/admin/domains')
    await w.find('button[aria-label="移除 qq.com"]').trigger('click')
    await flushPromises()
    expect(removed).toBe(0)
    await w.find('button[aria-label="确认移除 qq.com"]').trigger('click')
    await flushPromises()
    expect(removed).toBe(1)
    expect(w.find('[role=status]').text()).toContain('已有账户不受影响')
    expect(w.find('table').text()).not.toContain('qq.com')
  })

  it.each([['config', 2, '这里只能查看'], ['any', 1, '不限域名']])('is read-only when the source is %s', async (s, tables, text) => {
    source = s
    if (s === 'any') items = items.map(d => ({ ...d, listed: false }))
    const w = await open(DomainsView, '/admin/domains')
    expect(w.text()).toContain(text)
    expect(w.find('form').exists()).toBe(false)
    expect(w.find('table button').exists()).toBe(false)
    expect(w.findAll('table')).toHaveLength(tables)
  })
})

describe('accounts page', () => {
  it('filters by the domain in the address until all are shown', async () => {
    const asked: (string | null)[] = []
    routes['GET /api/v1/admin/users'] = (_, url) => {
      asked.push(url.searchParams.get('domain'))
      return { status: 200, body: { items: [] } }
    }
    const w = await open(UsersView, '/admin/users?domain=corp.example')
    expect(w.text()).toContain('只看 corp.example 邮箱的账户')
    await w.find('.notice-info button').trigger('click')
    await flushPromises()
    expect(asked).toEqual(['corp.example', null])
    expect(router.currentRoute.value.fullPath).toBe('/admin/users')
    w.unmount()
  })

  it('reloads the accounts when navigation changes or clears the domain on the same page', async () => {
    const asked: (string | null)[] = []
    routes['GET /api/v1/admin/users'] = (_, url) => {
      asked.push(url.searchParams.get('domain'))
      return { status: 200, body: { items: [] } }
    }
    const App = (await import('@/App.vue')).default
    const w = await open(App, '/admin/users?domain=corp.example')
    await w.get('a[href="/admin/users"]').trigger('click')
    await flushPromises()
    expect(router.currentRoute.value.fullPath).toBe('/admin/users')
    expect(w.text()).not.toContain('只看 corp.example')

    await router.push('/admin/users?domain=qq.com')
    await flushPromises()
    expect(w.text()).toContain('只看 qq.com 邮箱的账户')
    await router.push('/admin/users?domain=163.com')
    await flushPromises()
    expect(w.text()).toContain('只看 163.com 邮箱的账户')
    expect(asked).toEqual(['corp.example', null, 'qq.com', '163.com'])
    w.unmount()
  })
})
