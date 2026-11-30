import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useEffect } from 'react'
import { HashRouter, MemoryRouter, Route, Routes, useLocation, useNavigationType } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { catalogApi } from '../src/api/catalog'
import type { LibrariesDto, MovieDto } from '../src/api/contracts'
import * as media from '../src/lib/media'
import { AppProviders } from '../src/react/AppProviders'
import { useReactAuthStore } from '../src/react/auth-store'
import { MediaWallPage } from '../src/react/media/MediaWallPage'
import { useReactMediaWallStore } from '../src/react/media-wall-store'
import { useViewHistory, ViewHistoryProvider } from '../src/react/view-history'
import authFixture from './fixtures/json/auth-login.json'
import detailFixture from './fixtures/json/item-detail.json'

function NavigationProbe() {
  const location = useLocation()
  const type = useNavigationType()
  return <output data-testid="wall-location">{`${location.pathname}${location.search}|${type}`}</output>
}

function DetailReturnPage() {
  const history = useViewHistory()
  return <button type="button" onClick={() => history.backFromItem('/items')}>返回媒体墙</button>
}

function Harness({ initialEntry }: { initialEntry: string }) {
  const wallCount = () => useReactMediaWallStore.getState().items.length
  return <AppProviders>
    <MemoryRouter initialEntries={[initialEntry]}>
      <ViewHistoryProvider wallCount={wallCount}>
        <NavigationProbe />
        <Routes>
          <Route path="/items" element={<MediaWallPage />} />
          <Route path="/item/:id" element={<DetailReturnPage />} />
        </Routes>
      </ViewHistoryProvider>
    </MemoryRouter>
  </AppProviders>
}

function BrowserHarness() {
  const wallCount = () => useReactMediaWallStore.getState().items.length
  return <AppProviders><HashRouter><ViewHistoryProvider wallCount={wallCount}>
    <NavigationProbe />
    <Routes>
      <Route path="/items" element={<MediaWallPage />} />
      <Route path="/item/:id" element={<DetailReturnPage />} />
    </Routes>
  </ViewHistoryProvider></HashRouter></AppProviders>
}

const movie = detailFixture.movie as MovieDto
const initialScrollYDescriptor = Object.getOwnPropertyDescriptor(window, 'scrollY')

function reset() {
  useReactMediaWallStore.getState().invalidateLibraries()
  useReactAuthStore.setState({ token: null, user: null, initialized: null, phase: 'anonymous', error: '', submitting: false, expiration: 0 })
}

afterEach(() => {
  reset()
  if (initialScrollYDescriptor) Object.defineProperty(window, 'scrollY', initialScrollYDescriptor)
  else Reflect.deleteProperty(window, 'scrollY')
  vi.restoreAllMocks()
})

describe('React media wall page', () => {
  it('loads the library and carries filter pushes plus debounced search replacement into the URL', async () => {
    const user = userEvent.setup()
    useReactAuthStore.setState({ token: 'test-token', user: authFixture.User, phase: 'authenticated' })
    let finishDirectory!: (value: LibrariesDto) => void
    const libraries = vi.spyOn(catalogApi, 'libraries').mockReturnValue(new Promise((resolve) => { finishDirectory = resolve }))
    const items = vi.spyOn(catalogApi, 'items').mockResolvedValue({ items: [movie], total: 1, image_tags: {} })
    render(<Harness initialEntry="/items?status=success" />)

    await waitFor(() => expect(items).toHaveBeenCalledTimes(1))
    expect(libraries).toHaveBeenCalledTimes(1)
    await act(() => finishDirectory({ items: [{ Id: 1, Name: '影视库', Path: '/media', Type: 'mixed' }], total: 1 }))
    expect(await screen.findByRole('region', { name: '影视库' })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /电影/ })).toHaveAttribute('aria-selected', 'false')
    await user.click(screen.getByRole('tab', { name: /电影/ }))

    await waitFor(() => expect(screen.getByTestId('wall-location')).toHaveTextContent('/items?status=success&media_type=Movie|PUSH'))
    await user.type(screen.getByRole('textbox', { name: '搜索标题 / 番号 / 原名' }), 'ABF-005')
    await waitFor(() => expect(screen.getByTestId('wall-location')).toHaveTextContent('/items?status=success&media_type=Movie&search=ABF-005|REPLACE'), { timeout: 2000 })
    await waitFor(() => expect(items.mock.calls.at(-1)?.[0].get('search')).toBe('ABF-005'))
    expect(items.mock.calls.at(-1)?.[0].get('media_type')).toBe('Movie')
    expect(libraries).toHaveBeenCalledTimes(1)
    expect(screen.getByRole('button', { name: '清除入库：已入库' })).toBeInTheDocument()
  })

  it('preserves query context while changing sort order and resets the wall only when query changes', async () => {
    const user = userEvent.setup()
    useReactAuthStore.setState({ token: 'test-token', user: authFixture.User, phase: 'authenticated' })
    vi.spyOn(catalogApi, 'libraries').mockResolvedValue({ items: [], total: 0 })
    const items = vi.spyOn(catalogApi, 'items').mockResolvedValue({ items: [movie], total: 1, image_tags: {} })
    render(<Harness initialEntry="/items?tag=深夜系列&sort=title&order=asc" />)

    await screen.findByRole('region', { name: '影视库' })
    await user.selectOptions(screen.getByRole('combobox', { name: '排序方向' }), 'desc')
    await waitFor(() => expect(screen.getByTestId('wall-location')).toHaveTextContent('/items?tag=%E6%B7%B1%E5%A4%9C%E7%B3%BB%E5%88%97&sort=title&order=desc|PUSH'))
    expect(items.mock.calls.at(-1)?.[0].get('tag')).toBe('深夜系列')
    expect(items.mock.calls.at(-1)?.[0].get('order')).toBe('desc')
  })

  it('loads movies when filtering by library', async () => {
    useReactAuthStore.setState({ token: 'test-token', user: authFixture.User, phase: 'authenticated' })
    vi.spyOn(catalogApi, 'libraries').mockResolvedValue({ items: [{ Id: 2, Name: 'guangya', Path: '/media/guangya', Type: 'movies' }], total: 1 })
    const items = vi.spyOn(catalogApi, 'items').mockResolvedValue({ items: [movie], total: 1, image_tags: {} })
    render(<Harness initialEntry="/items?library_id=2" />)

    expect(await screen.findByRole('region', { name: '影视库' })).toBeInTheDocument()
    await waitFor(() => expect(items).toHaveBeenCalled())
    expect(items.mock.calls.at(-1)?.[0].get('library_id')).toBe('2')
    expect(await screen.findByRole('button', { name: '清除媒体库：guangya' })).toBeInTheDocument()
    expect(await screen.findByRole('button', { name: new RegExp(`查看 ${movie.Title} 详情`) })).toBeInTheDocument()
  })

  it('only rerenders the card whose user data changed', async () => {
    useReactAuthStore.setState({ token: 'test-token', user: authFixture.User, phase: 'authenticated' })
    vi.spyOn(catalogApi, 'libraries').mockResolvedValue({ items: [], total: 0 })
    vi.spyOn(catalogApi, 'items').mockResolvedValue({ items: [movie, { ...movie, id: movie.id + 1 }], total: 2, image_tags: {} })
    const cardRender = vi.spyOn(media, 'numberUnlessInTitle')
    render(<Harness initialEntry="/items" />)
    await waitFor(() => expect(document.querySelectorAll('.wall-card')).toHaveLength(2))
    cardRender.mockClear()

    act(() => useReactMediaWallStore.getState().recordWrite({ path: `/Users/1/FavoriteItems/${movie.id}`, method: 'POST', json: undefined }))

    expect(document.querySelectorAll('.wall-badge.fav')).toHaveLength(1)
    expect(cardRender).toHaveBeenCalledTimes(1)
  })

  it('returns from detail with 300 loaded cards, the original focus and scroll, without refetching pages', async () => {
    const user = userEvent.setup()
    useReactAuthStore.setState({ token: 'test-token', user: authFixture.User, phase: 'authenticated' })
    const libraries = vi.spyOn(catalogApi, 'libraries').mockResolvedValue({ items: [], total: 0 })
    const items = vi.spyOn(catalogApi, 'items').mockImplementation(async (query) => {
      const offset = Number(query.get('offset'))
      const count = Math.min(Number(query.get('limit')), 350 - offset)
      return { items: Array.from({ length: count }, (_, index) => ({ ...movie, id: offset + index + 1 })), total: 350, image_tags: {} }
    })
    vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(() => ({
      x: 0, y: 10000, top: 10000, right: 0, bottom: 10000, left: 0, width: 0, height: 0, toJSON: () => ({}),
    }))
    Object.defineProperty(window, 'scrollY', { configurable: true, value: 1800 })
    const scroll = vi.spyOn(window, 'scrollTo').mockImplementation(() => {})
    window.history.replaceState({}, '', '/admin#/items?status=success')
    render(<BrowserHarness />)

    await screen.findByRole('region', { name: '影视库' })
    await waitFor(() => expect(items).toHaveBeenCalledTimes(1))
    await user.click(await screen.findByRole('button', { name: '加载更多' }))
    await waitFor(() => expect(items).toHaveBeenCalledTimes(2))
    await user.click(await screen.findByRole('button', { name: '加载更多' }))
    await waitFor(() => expect(items).toHaveBeenCalledTimes(3))
    expect(document.querySelectorAll('.wall-card')).toHaveLength(300)

    const visitedCard = document.querySelector<HTMLElement>('.wall-card[data-play="250"]')
    expect(visitedCard).not.toBeNull()
    await user.click(visitedCard!)
    expect(await screen.findByRole('button', { name: '返回媒体墙' })).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: '返回媒体墙' }))

    await waitFor(() => expect(document.querySelectorAll('.wall-card')).toHaveLength(300), { timeout: 8000 })
    await waitFor(() => {
      const originalCard = document.querySelector<HTMLElement>('.wall-card[data-play="250"]')
      expect(originalCard).not.toBeNull()
      expect(document.activeElement).toBe(originalCard)
    }, { timeout: 5000 })
    await waitFor(() => expect(scroll).toHaveBeenCalledWith(0, 1800), { timeout: 5000 })
    expect(items).toHaveBeenCalledTimes(3)
    expect(libraries).toHaveBeenCalledTimes(1)
    expect(screen.getByTestId('wall-location')).toHaveTextContent('/items?status=success|POP')

    const afterExpiry = Date.now() + 61_000
    vi.spyOn(Date, 'now').mockReturnValue(afterExpiry)
    let finishDirectory!: (value: LibrariesDto) => void
    libraries.mockReturnValueOnce(new Promise((resolve) => { finishDirectory = resolve }))
    await user.click(document.querySelector<HTMLElement>('.wall-card[data-play="250"]')!)
    await user.click(await screen.findByRole('button', { name: '返回媒体墙' }))

    await waitFor(() => expect(libraries).toHaveBeenCalledTimes(2))
    await waitFor(() => expect(document.activeElement).toBe(document.querySelector('.wall-card[data-play="250"]')))
    expect(document.querySelectorAll('.wall-card')).toHaveLength(300)
    expect(items).toHaveBeenCalledTimes(3)

    await act(() => finishDirectory({ items: [], total: 0 }))
    await waitFor(() => expect(items).toHaveBeenCalledTimes(4))
    expect(items.mock.lastCall?.[0].get('offset')).toBe('0')
    expect(items.mock.lastCall?.[0].get('limit')).toBe('300')
  }, 15000)
})
