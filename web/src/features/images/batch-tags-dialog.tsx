import { useId, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { t } from '@/i18n'
import { toast } from 'sonner'
import { errorText } from '@/lib/server-text'
import { cn } from '@/lib/utils'
import { useMessages } from '@/context/locale-provider'
import { Button } from '@/components/ui/button'
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/ui/dialog'
import { Input } from '@/components/ui/input'
import { Label } from '@/components/ui/label'
import { imagesQueryKey } from './data'
import {
  batchTagImages,
  parseTags,
  type TagItem,
  tagsQueryKey,
  tagsQueryOptions,
} from './tags'

type BatchTagsDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  ids: string[] // 选中的图片
  onDone: () => void // 修改完成后收起多选
}

/** 给选中的图片批量追加或移除标签。 */
export function BatchTagsDialog({
  open,
  onOpenChange,
  ids,
  onDone,
}: BatchTagsDialogProps) {
  const messages = useMessages()
  const m = messages.images
  const queryClient = useQueryClient()
  const listId = useId()
  const known = useQuery({ ...tagsQueryOptions(), enabled: open })
  const knownTags = known.data?.items ?? []
  const [add, setAdd] = useState('')
  const [remove, setRemove] = useState('')
  const addTags = parseTags(add)
  const removeTags = parseTags(remove)

  const run = useMutation({
    mutationFn: () => batchTagImages(ids, addTags, removeTags),
    onSuccess: (res) => {
      if (res.failed.length > 0) {
        toast.warning(
          t(m.batchTagsPartial, {
            updated: res.updated,
            failed: res.failed.length,
            error: errorText(res.failed[0]),
          })
        )
      } else {
        toast.success(t(m.batchTagsDone, { count: res.updated }))
      }
      void queryClient.invalidateQueries({ queryKey: imagesQueryKey })
      void queryClient.invalidateQueries({ queryKey: tagsQueryKey })
      setAdd('')
      setRemove('')
      onOpenChange(false)
      onDone()
    },
  })

  const handleOpenChange = (nextOpen: boolean) => {
    if (!nextOpen) {
      setAdd('')
      setRemove('')
    }
    onOpenChange(nextOpen)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className='sm:max-w-md'>
        <DialogHeader>
          <DialogTitle>
            {t(m.batchTagsTitle, { count: ids.length })}
          </DialogTitle>
          <DialogDescription>{m.batchTagsDesc}</DialogDescription>
        </DialogHeader>
        <div className='space-y-4'>
          <div className='space-y-2'>
            <Label htmlFor='batch-tags-add'>{m.batchTagsAdd}</Label>
            <Input
              id='batch-tags-add'
              list={listId}
              value={add}
              placeholder={m.tagsPlaceholder}
              onChange={(e) => setAdd(e.target.value)}
            />
            <KnownTagChips
              items={knownTags}
              active={addTags}
              onToggle={(tag) => setAdd(toggleDraftTag(add, tag))}
            />
          </div>
          <div className='space-y-2'>
            <Label htmlFor='batch-tags-remove'>{m.batchTagsRemove}</Label>
            <Input
              id='batch-tags-remove'
              list={listId}
              value={remove}
              placeholder={m.tagsPlaceholder}
              onChange={(e) => setRemove(e.target.value)}
            />
            <KnownTagChips
              items={knownTags}
              active={removeTags}
              onToggle={(tag) => setRemove(toggleDraftTag(remove, tag))}
            />
          </div>
          {knownTags.length > 0 && (
            <p className='text-xs text-muted-foreground'>{m.knownTagsHint}</p>
          )}
          <datalist id={listId}>
            {knownTags.map((tg) => (
              <option key={tg.name} value={tg.name} />
            ))}
          </datalist>
        </div>
        <DialogFooter>
          <Button variant='outline' onClick={() => handleOpenChange(false)}>
            {messages.common.cancel}
          </Button>
          <Button
            disabled={
              run.isPending || (addTags.length === 0 && removeTags.length === 0)
            }
            onClick={() => run.mutate()}
          >
            {m.batchTagsApply}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/** 切换输入框草稿中是否包含指定标签,保持规范的逗号分隔格式。 */
function toggleDraftTag(raw: string, tag: string): string {
  const current = parseTags(raw)
  const next = current.includes(tag)
    ? current.filter((item) => item !== tag)
    : [...current, tag]
  return next.join(', ')
}

/** 已有标签的快捷点选胶囊列;无已有标签时不渲染。 */
function KnownTagChips({
  items,
  active,
  onToggle,
}: {
  items: TagItem[]
  active: string[]
  onToggle: (tag: string) => void
}) {
  if (items.length === 0) return null
  return (
    <div className='flex max-h-24 flex-wrap gap-1.5 overflow-y-auto pt-0.5'>
      {items.map((tg) => {
        const selected = active.includes(tg.name)
        return (
          <button
            key={tg.name}
            type='button'
            onClick={() => onToggle(tg.name)}
            className={cn(
              'rounded-md border px-2 py-0.5 text-xs transition-colors',
              selected
                ? 'border-primary/40 bg-primary/10 text-primary'
                : 'border-border bg-muted/40 text-muted-foreground hover:bg-accent hover:text-accent-foreground'
            )}
          >
            {tg.name}
          </button>
        )
      })}
    </div>
  )
}
