import { useEffect, useMemo, useState } from 'react'
import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
} from '@tanstack/react-query'
import { getRouteApi, Link } from '@tanstack/react-router'
import { t } from '@/i18n'
import {
  ArrowUpDown,
  BookOpen,
  CheckSquare,
  ChevronDown,
  Copy,
  ImageOff,
  Images as ImagesIcon,
  Import,
  Search,
  SlidersHorizontal,
  Tags,
  Trash2,
  Upload,
  X,
} from 'lucide-react'
import { toast } from 'sonner'
import { copyText } from '@/lib/clipboard'
import { errorText } from '@/lib/server-text'
import { useSession } from '@/lib/session'
import { cn } from '@/lib/utils'
import { useMessages } from '@/context/locale-provider'
import { useServerConfig } from '@/hooks/use-server-config'
import { Page } from '@/components/layout/page'
import { Button } from '@/components/ui/button'
import { Card, CardContent } from '@/components/ui/card'
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/ui/dropdown-menu'
import { Input } from '@/components/ui/input'
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/ui/select'
import { Skeleton } from '@/components/ui/skeleton'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { QueryState } from '@/components/query-state'
import { BatchPatchDialog } from './batch-patch-dialog'
import { BatchTagsDialog } from './batch-tags-dialog'
import {
  BATCH_DELETE_MAX,
  batchDeleteImages,
  copyFormats,
  deleteWarning,
  type ImageItem,
  imagesQueryKey,
  imagesQueryOptions,
  shareURL,
  toListParams,
} from './data'
import { ImageDetailSheet } from './detail-sheet'
import { ActiveFilterChips, type FilterPatch, ImageFilters } from './filters'
import { GridPagination } from './grid-pagination'
import { ImageCard } from './image-card'
import {
  hasFilters,
  IMAGE_SORTS,
  type ImageSort,
  type ImagesSearch,
  PAGE_SIZE,
} from './search'
import { tagsQueryKey } from './tags'
import { UploadDialog } from './upload-dialog'

const route = getRouteApi('/_authenticated/images/')

const gridClass =
  'grid grid-cols-2 gap-4 @xl/content:grid-cols-3 @3xl/content:grid-cols-4 @6xl/content:grid-cols-6'

/** 跨页保存在内存中的已选图片切面。 */
type SelectedImage = Pick<ImageItem, 'id' | 'url' | 'private'>

function toSummary(img: ImageItem): SelectedImage {
  return { id: img.id, url: img.url, private: img.private }
}

/** 仅由过滤条件拼成的签名,不含 page / sort / view,翻页与切换排序不丢跨页勾选。 */
function buildFilterKey(s: ImagesSearch): string {
  return JSON.stringify([
    s.q ?? '',
    s.user ?? '',
    s.token,
    s.since ?? '',
    s.until ?? '',
    Boolean(s.exempt),
    s.private ?? null,
    s.tag ?? '',
  ])
}

/** 计算单点或按住 Shift 区间连选后的新选中集合;达到上限时返回 hitMax。 */
function applyToggle(
  prev: ReadonlyMap<string, SelectedImage>,
  items: ImageItem[],
  anchorId: string | null,
  target: ImageItem,
  shiftKey: boolean
): { next: Map<string, SelectedImage>; hitMax: boolean } {
  const next = new Map(prev)
  const anchorIdx = anchorId ? items.findIndex((i) => i.id === anchorId) : -1
  const targetIdx = items.findIndex((i) => i.id === target.id)
  if (shiftKey && anchorIdx !== -1 && targetIdx !== -1) {
    const [lo, hi] = [
      Math.min(anchorIdx, targetIdx),
      Math.max(anchorIdx, targetIdx),
    ]
    const shouldSelect = !prev.has(target.id)
    let hitMax = false
    for (const img of items.slice(lo, hi + 1)) {
      if (!shouldSelect) {
        next.delete(img.id)
      } else if (!next.has(img.id)) {
        if (next.size >= BATCH_DELETE_MAX) {
          hitMax = true
          break
        }
        next.set(img.id, toSummary(img))
      }
    }
    return { next, hitMax }
  }
  if (next.has(target.id)) {
    next.delete(target.id)
    return { next, hitMax: false }
  }
  if (next.size >= BATCH_DELETE_MAX) return { next, hitMax: true }
  next.set(target.id, toSummary(target))
  return { next, hitMax: false }
}

/** 图片页:缩略卡片网格 + 搜索 / 多维筛选 / 排序 + 跨页多选批量操作 + 详情抽屉 + 上传对话框。 */
export function Images() {
  const m = useMessages()
  const search = route.useSearch()
  const navigate = route.useNavigate()
  const { user } = useSession()
  const isAdmin = user.role === 'admin'
  const config = useServerConfig()
  const queryClient = useQueryClient()

  const params = useMemo(() => toListParams(search), [search])
  const list = useQuery({
    ...imagesQueryOptions(params),
    placeholderData: keepPreviousData,
  })
  const items = list.data?.items ?? []
  const total = list.data?.total
  const pageCount =
    total === undefined ? undefined : Math.max(1, Math.ceil(total / PAGE_SIZE))

  // 删空末页或手改地址越界时回到最后一页。
  useEffect(() => {
    if (pageCount !== undefined && search.page > pageCount) {
      void navigate({
        replace: true,
        search: (prev) => ({
          ...prev,
          page: pageCount === 1 ? undefined : pageCount,
        }),
      })
    }
  }, [pageCount, search.page, navigate])

  const applyFilter = (patch: FilterPatch & { q?: string }) =>
    void navigate({
      search: (prev) => ({ ...prev, ...patch, page: undefined }),
    })
  const setSort = (sort: ImageSort) =>
    void navigate({ search: (prev) => ({ ...prev, sort, page: undefined }) })
  const setPage = (page: number) =>
    void navigate({
      search: (prev) => ({ ...prev, page: page === 1 ? undefined : page }),
    })
  const openDetail = (id: string) =>
    void navigate({ search: (prev) => ({ ...prev, view: id }) })
  const closeDetail = () =>
    void navigate({ search: (prev) => ({ ...prev, view: undefined }) })
  const filterByTag = (tag: string) =>
    void navigate({
      search: (prev) => ({ ...prev, tag, page: undefined, view: undefined }),
    })

  const [selecting, setSelecting] = useState(false)
  const [selected, setSelected] = useState<ReadonlyMap<string, SelectedImage>>(
    () => new Map()
  )
  const [anchorId, setAnchorId] = useState<string | null>(null)
  const [confirmBatch, setConfirmBatch] = useState(false)
  const [tagBatch, setTagBatch] = useState(false)
  const [patchBatch, setPatchBatch] = useState(false)
  const [uploadOpen, setUploadOpen] = useState(false)

  // 仅当过滤条件改变时清空已选集合;翻页与切换排序保留跨页勾选。
  const filterKey = buildFilterKey(search)
  const [syncedFilterKey, setSyncedFilterKey] = useState(filterKey)
  if (filterKey !== syncedFilterKey) {
    setSyncedFilterKey(filterKey)
    setSelected(new Map())
    setAnchorId(null)
  }

  // 当前页卡片的私有标记或地址更新后(如在详情抽屉里切换私有开关),同步刷新已选摘要。
  const staleItem = items.find((img) => {
    const cur = selected.get(img.id)
    return (
      cur !== undefined && (cur.private !== img.private || cur.url !== img.url)
    )
  })
  if (staleItem) {
    const next = new Map(selected)
    for (const img of items) {
      if (next.has(img.id)) next.set(img.id, toSummary(img))
    }
    setSelected(next)
  }

  const exitSelecting = () => {
    setSelecting(false)
    setSelected(new Map())
    setAnchorId(null)
  }
  const toggleSelect = (target: ImageItem, shiftKey: boolean) => {
    const { next, hitMax } = applyToggle(
      selected,
      items,
      anchorId,
      target,
      shiftKey
    )
    if (hitMax) toast.warning(t(m.images.maxSelect, { max: BATCH_DELETE_MAX }))
    setSelected(next)
    setAnchorId(target.id)
  }
  const allPageSelected =
    items.length > 0 && items.every((i) => selected.has(i.id))
  const togglePage = () => {
    const next = new Map(selected)
    if (allPageSelected) {
      for (const img of items) next.delete(img.id)
      setSelected(next)
      return
    }
    let hitMax = false
    for (const img of items) {
      if (!next.has(img.id)) {
        if (next.size >= BATCH_DELETE_MAX) {
          hitMax = true
          break
        }
        next.set(img.id, toSummary(img))
      }
    }
    if (hitMax) toast.warning(t(m.images.maxSelect, { max: BATCH_DELETE_MAX }))
    setSelected(next)
  }
  const removeSelectedId = (id: string) => {
    if (!selected.has(id)) return
    const next = new Map(selected)
    next.delete(id)
    setSelected(next)
  }

  const refresh = () => {
    void queryClient.invalidateQueries({ queryKey: imagesQueryKey })
    void queryClient.invalidateQueries({ queryKey: tagsQueryKey })
  }
  const batch = useMutation({
    mutationFn: () => batchDeleteImages([...selected.keys()]),
    onSuccess: (res) => {
      if (res.failed.length > 0) {
        toast.warning(
          t(m.images.batchPartial, {
            deleted: res.deleted,
            failed: res.failed.length,
            error: errorText(res.failed[0]),
          })
        )
      } else {
        toast.success(t(m.images.batchDeleted, { count: res.deleted }))
      }
      setConfirmBatch(false)
      exitSelecting()
      refresh()
    },
  })

  const selectedIds = useMemo(() => [...selected.keys()], [selected])

  return (
    <Page
      title={m.images.title}
      description={
        <>
          {isAdmin ? m.images.scopeAll : m.images.scopeMine}
          {total !== undefined && ` · ${t(m.images.total, { total })}`}
        </>
      }
      actions={
        <ImagesToolbar
          isAdmin={isAdmin}
          search={search}
          selecting={selecting}
          onFilter={applyFilter}
          onSort={setSort}
          onToggleSelecting={() =>
            selecting ? exitSelecting() : setSelecting(true)
          }
          onOpenUpload={() => setUploadOpen(true)}
        />
      }
    >
      <ActiveFilterChips
        isAdmin={isAdmin}
        search={search}
        onChange={applyFilter}
      />

      <QueryState query={list} skeleton={<GridSkeleton />}>
        {items.length === 0 ? (
          <EmptyState
            filtered={hasFilters(search)}
            onUpload={() => setUploadOpen(true)}
            onClear={() =>
              applyFilter({
                q: undefined,
                user: undefined,
                token: undefined,
                since: undefined,
                until: undefined,
                exempt: undefined,
                private: undefined,
                tag: undefined,
              })
            }
          />
        ) : (
          <div
            className={cn(
              gridClass,
              list.isPlaceholderData && 'opacity-60 transition-opacity'
            )}
          >
            {items.map((img) => (
              <ImageCard
                key={img.id}
                image={img}
                selecting={selecting}
                selected={selected.has(img.id)}
                onOpen={openDetail}
                onToggle={toggleSelect}
                onTagClick={filterByTag}
              />
            ))}
          </div>
        )}
        {pageCount !== undefined && (
          <GridPagination
            page={search.page}
            pageCount={pageCount}
            onChange={setPage}
          />
        )}
      </QueryState>

      {selecting && (
        <SelectionBar
          selected={selected}
          allPageSelected={allPageSelected}
          baseURL={config?.base_url}
          onTogglePage={togglePage}
          onOpenTags={() => setTagBatch(true)}
          onOpenPatch={() => setPatchBatch(true)}
          onOpenDelete={() => setConfirmBatch(true)}
          onExit={exitSelecting}
        />
      )}

      <ConfirmDialog
        open={confirmBatch}
        onOpenChange={setConfirmBatch}
        title={t(m.images.batchDeleteTitle, { count: selected.size })}
        desc={deleteWarning(m.images, config?.delete_grace_minutes)}
        confirmText={m.images.batchDelete}
        destructive
        isLoading={batch.isPending}
        handleConfirm={() => batch.mutate()}
      />

      <BatchTagsDialog
        open={tagBatch}
        onOpenChange={setTagBatch}
        ids={selectedIds}
        onDone={exitSelecting}
      />

      <BatchPatchDialog
        open={patchBatch}
        onOpenChange={setPatchBatch}
        ids={selectedIds}
        isAdmin={isAdmin}
        onDone={exitSelecting}
      />

      <ImageDetailSheet
        id={search.view}
        isAdmin={isAdmin}
        onClose={closeDetail}
        onTagClick={filterByTag}
        onDeleted={removeSelectedId}
      />
      <UploadDialog
        open={uploadOpen}
        onOpenChange={setUploadOpen}
        onUploaded={refresh}
      />
    </Page>
  )
}

function ImagesToolbar({
  isAdmin,
  search,
  selecting,
  onFilter,
  onSort,
  onToggleSelecting,
  onOpenUpload,
}: {
  isAdmin: boolean
  search: ImagesSearch
  selecting: boolean
  onFilter: (patch: FilterPatch & { q?: string }) => void
  onSort: (sort: ImageSort) => void
  onToggleSelecting: () => void
  onOpenUpload: () => void
}) {
  const m = useMessages()
  // 输入框是地址栏 q 的草稿:地址栏变了(后退、清除筛选)草稿跟着重置。
  const [keyword, setKeyword] = useState(search.q ?? '')
  const [syncedQ, setSyncedQ] = useState(search.q)
  if (search.q !== syncedQ) {
    setSyncedQ(search.q)
    setKeyword(search.q ?? '')
  }

  return (
    <div className='flex flex-wrap items-center gap-2'>
      <form
        className='relative min-w-48 flex-1'
        onSubmit={(e) => {
          e.preventDefault()
          onFilter({ q: keyword.trim() || undefined })
        }}
      >
        <Search className='pointer-events-none absolute start-2.5 top-1/2 size-4 -translate-y-1/2 text-muted-foreground' />
        <Input
          value={keyword}
          onChange={(e) => setKeyword(e.target.value)}
          placeholder={m.images.searchPlaceholder}
          className='w-full ps-8 sm:w-56'
          aria-label={m.common.search}
        />
      </form>
      <Select value={search.sort} onValueChange={(v) => onSort(v as ImageSort)}>
        <SelectTrigger
          className='w-auto gap-1.5'
          aria-label={m.images.sortLabel}
        >
          <ArrowUpDown className='size-4 text-muted-foreground' />
          <SelectValue />
        </SelectTrigger>
        <SelectContent align='end'>
          {IMAGE_SORTS.map((key) => (
            <SelectItem key={key} value={key}>
              {m.images.sort[key]}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
      <ImageFilters isAdmin={isAdmin} search={search} onChange={onFilter} />
      <Button
        variant={selecting ? 'secondary' : 'outline'}
        onClick={onToggleSelecting}
      >
        {selecting ? <X /> : <CheckSquare />}
        {selecting ? m.images.cancelSelect : m.images.select}
      </Button>
      <Button variant='outline' asChild>
        <Link to='/imports' search={{ new: true }}>
          <Import />
          {m.imports.entry}
        </Link>
      </Button>
      <Button onClick={onOpenUpload}>
        <Upload />
        {m.images.upload}
      </Button>
    </div>
  )
}

function SelectionBar({
  selected,
  allPageSelected,
  baseURL,
  onTogglePage,
  onOpenTags,
  onOpenPatch,
  onOpenDelete,
  onExit,
}: {
  selected: ReadonlyMap<string, SelectedImage>
  allPageSelected: boolean
  baseURL: string | undefined
  onTogglePage: () => void
  onOpenTags: () => void
  onOpenPatch: () => void
  onOpenDelete: () => void
  onExit: () => void
}) {
  const m = useMessages()
  const empty = selected.size === 0

  const copySelected = async (label: string, build: (u: string) => string) => {
    const all = [...selected.values()]
    const pub = all.filter((item) => !item.private)
    const skipped = all.length - pub.length
    if (pub.length === 0) {
      toast.warning(m.images.batchCopyAllPrivate)
      return
    }
    const text = pub
      .map((item) => build(shareURL(item.url, baseURL)))
      .join('\n')
    if (!(await copyText(text))) return
    if (skipped > 0) {
      toast.warning(
        t(m.images.batchCopiedSkipPrivate, {
          copied: pub.length,
          format: label,
          skipped,
        })
      )
    } else {
      toast.success(
        t(m.images.copiedAllAs, { count: pub.length, format: label })
      )
    }
  }

  return (
    <div className='fixed bottom-6 left-1/2 z-20 flex max-w-[calc(100vw-2rem)] -translate-x-1/2 flex-wrap items-center justify-center gap-2 rounded-xl border bg-popover px-4 py-2.5 text-popover-foreground shadow-lg'>
      <span className='text-sm font-medium tabular-nums'>
        {t(m.images.selectedCount, { count: selected.size })}
      </span>
      <Button variant='ghost' size='sm' onClick={onTogglePage}>
        {allPageSelected ? m.images.deselectPage : m.images.selectPage}
      </Button>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button variant='outline' size='sm' disabled={empty}>
            <Copy />
            {m.images.copyLink}
            <ChevronDown className='opacity-60' />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align='center'>
          {copyFormats.map((f) => (
            <DropdownMenuItem
              key={f.key}
              onClick={() => void copySelected(f.label, f.build)}
            >
              {f.label}
            </DropdownMenuItem>
          ))}
        </DropdownMenuContent>
      </DropdownMenu>
      <Button variant='outline' size='sm' disabled={empty} onClick={onOpenTags}>
        <Tags />
        {m.images.batchTags}
      </Button>
      <Button
        variant='outline'
        size='sm'
        disabled={empty}
        onClick={onOpenPatch}
      >
        <SlidersHorizontal />
        {m.images.batchPatch}
      </Button>
      <Button
        variant='destructive'
        size='sm'
        disabled={empty}
        onClick={onOpenDelete}
      >
        <Trash2 />
        {m.images.batchDelete}
      </Button>
      <Button variant='outline' size='sm' onClick={onExit}>
        {m.common.cancel}
      </Button>
    </div>
  )
}

function GridSkeleton() {
  return (
    <div className={gridClass}>
      {Array.from({ length: 12 }, (_, i) => (
        <div key={i} className='overflow-hidden rounded-xl border bg-card'>
          <Skeleton className='aspect-[4/3] rounded-none' />
          <div className='space-y-2 px-3 py-2.5'>
            <Skeleton className='h-4 w-3/4' />
            <Skeleton className='h-3 w-1/3' />
          </div>
        </div>
      ))}
    </div>
  )
}

/** 空态:没有任何图时引导上传或看指南;筛选无匹配时引导清除筛选。 */
function EmptyState({
  filtered,
  onUpload,
  onClear,
}: {
  filtered: boolean
  onUpload: () => void
  onClear: () => void
}) {
  const m = useMessages()
  return (
    <Card>
      <CardContent className='flex flex-col items-center gap-4 py-14 text-center'>
        <span className='flex size-14 items-center justify-center rounded-full bg-muted text-muted-foreground'>
          {filtered ? (
            <ImageOff className='size-7' />
          ) : (
            <ImagesIcon className='size-7' />
          )}
        </span>
        <div className='space-y-1'>
          <p className='font-medium'>
            {filtered ? m.images.noMatchTitle : m.images.emptyTitle}
          </p>
          <p className='text-sm text-muted-foreground'>
            {filtered ? m.images.noMatchDesc : m.images.emptyDesc}
          </p>
        </div>
        {filtered ? (
          <Button variant='outline' onClick={onClear}>
            {m.images.clearFilters}
          </Button>
        ) : (
          <div className='flex flex-wrap justify-center gap-2'>
            <Button onClick={onUpload}>
              <Upload />
              {m.images.uploadFirst}
            </Button>
            <Button variant='outline' asChild>
              <Link to='/guide'>
                <BookOpen />
                {m.images.viewGuide}
              </Link>
            </Button>
          </div>
        )}
      </CardContent>
    </Card>
  )
}
