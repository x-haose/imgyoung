import { useState } from 'react'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { t } from '@/i18n'
import { Loader2 } from 'lucide-react'
import { toast } from 'sonner'
import { errorText } from '@/lib/server-text'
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
import {
  batchPatchImages,
  type BatchPatchRequest,
  imagesQueryKey,
} from './data'
import { Segmented } from './upload-options-fields'

const MAX_TTL_HOURS = 876000

type VisibilityChoice = 'unchanged' | 'public' | 'private'
type TtlChoice = 'unchanged' | 'permanent' | 'custom'
type ExemptChoice = 'unchanged' | 'exempt' | 'normal'

type BatchPatchDialogProps = {
  open: boolean
  onOpenChange: (open: boolean) => void
  ids: string[] // 选中的图片短 ID
  isAdmin: boolean // 清理豁免仅管理员可改
  onDone: () => void // 修改完成后收起多选
}

/** 批量修改选中图片的访问权限、有效期与冷图清理豁免。 */
export function BatchPatchDialog({
  open,
  onOpenChange,
  ids,
  isAdmin,
  onDone,
}: BatchPatchDialogProps) {
  const messages = useMessages()
  const m = messages.images
  const queryClient = useQueryClient()
  const [visibility, setVisibility] = useState<VisibilityChoice>('unchanged')
  const [ttl, setTtl] = useState<TtlChoice>('unchanged')
  const [hours, setHours] = useState('24')
  const [exempt, setExempt] = useState<ExemptChoice>('unchanged')

  const reset = () => {
    setVisibility('unchanged')
    setTtl('unchanged')
    setHours('24')
    setExempt('unchanged')
  }

  const parsedHours = Number(hours)
  const hoursValid =
    Number.isInteger(parsedHours) &&
    parsedHours >= 1 &&
    parsedHours <= MAX_TTL_HOURS
  const hasChange =
    visibility !== 'unchanged' ||
    ttl !== 'unchanged' ||
    (isAdmin && exempt !== 'unchanged')
  const canSubmit = hasChange && (ttl !== 'custom' || hoursValid)

  const run = useMutation({
    mutationFn: () =>
      batchPatchImages(
        buildPatchBody(ids, isAdmin, visibility, ttl, parsedHours, exempt)
      ),
    onSuccess: (res) => {
      if (res.failed.length > 0) {
        toast.warning(
          t(m.batchPatchPartial, {
            updated: res.updated,
            failed: res.failed.length,
            error: errorText(res.failed[0]),
          })
        )
      } else {
        toast.success(t(m.batchPatchDone, { count: res.updated }))
      }
      void queryClient.invalidateQueries({ queryKey: imagesQueryKey })
      void queryClient.invalidateQueries({ queryKey: ['cleanup'] })
      void queryClient.invalidateQueries({ queryKey: ['dashboard'] })
      reset()
      onOpenChange(false)
      onDone()
    },
  })

  const handleOpenChange = (nextOpen: boolean) => {
    if (!nextOpen) reset()
    onOpenChange(nextOpen)
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent className='sm:max-w-lg'>
        <DialogHeader>
          <DialogTitle>
            {t(m.batchPatchTitle, { count: ids.length })}
          </DialogTitle>
          <DialogDescription>{m.batchPatchDesc}</DialogDescription>
        </DialogHeader>
        <PatchFields
          isAdmin={isAdmin}
          visibility={visibility}
          ttl={ttl}
          hours={hours}
          exempt={exempt}
          onVisibility={setVisibility}
          onTtl={setTtl}
          onHours={setHours}
          onExempt={setExempt}
        />
        <DialogFooter>
          <Button variant='outline' onClick={() => handleOpenChange(false)}>
            {messages.common.cancel}
          </Button>
          <Button
            disabled={!canSubmit || run.isPending}
            onClick={() => run.mutate()}
          >
            {run.isPending && <Loader2 className='animate-spin' />}
            {m.batchPatchApply}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

function buildPatchBody(
  ids: string[],
  isAdmin: boolean,
  visibility: VisibilityChoice,
  ttl: TtlChoice,
  hours: number,
  exempt: ExemptChoice
): BatchPatchRequest {
  const body: BatchPatchRequest = { ids }
  if (visibility !== 'unchanged') body.private = visibility === 'private'
  if (ttl === 'permanent') body.ttl_hours = 0
  else if (ttl === 'custom') body.ttl_hours = hours
  if (isAdmin && exempt !== 'unchanged') {
    body.cleanup_exempt = exempt === 'exempt'
  }
  return body
}

function PatchFields({
  isAdmin,
  visibility,
  ttl,
  hours,
  exempt,
  onVisibility,
  onTtl,
  onHours,
  onExempt,
}: {
  isAdmin: boolean
  visibility: VisibilityChoice
  ttl: TtlChoice
  hours: string
  exempt: ExemptChoice
  onVisibility: (v: VisibilityChoice) => void
  onTtl: (v: TtlChoice) => void
  onHours: (v: string) => void
  onExempt: (v: ExemptChoice) => void
}) {
  const m = useMessages().images
  return (
    <div className='space-y-4'>
      <div className='space-y-1.5'>
        <div className='text-sm font-medium'>{m.filterVisibility}</div>
        <Segmented
          value={visibility}
          onChange={onVisibility}
          options={[
            { value: 'unchanged', label: m.batchPatchKeep },
            { value: 'public', label: m.batchPatchSetPublic },
            { value: 'private', label: m.batchPatchSetPrivate },
          ]}
        />
        {visibility !== 'unchanged' && (
          <p className='text-xs text-muted-foreground'>
            {m.batchPatchPrivateHint}
          </p>
        )}
      </div>
      <div className='space-y-1.5'>
        <div className='text-sm font-medium'>{m.ttl}</div>
        <div className='flex flex-wrap items-center gap-2'>
          <Segmented
            value={ttl}
            onChange={onTtl}
            options={[
              { value: 'unchanged', label: m.batchPatchKeep },
              { value: 'permanent', label: m.ttlNever },
              { value: 'custom', label: m.ttlCustom },
            ]}
          />
          {ttl === 'custom' && (
            <div className='flex items-center gap-1.5'>
              <Input
                type='number'
                min={1}
                max={MAX_TTL_HOURS}
                step={1}
                value={hours}
                onChange={(e) => onHours(e.target.value)}
                className='h-8 w-24'
                aria-label={m.hours}
              />
              <span className='text-xs text-muted-foreground'>{m.hours}</span>
            </div>
          )}
        </div>
        {ttl !== 'unchanged' && (
          <p className='text-xs text-muted-foreground'>{m.batchPatchTtlHint}</p>
        )}
      </div>
      {isAdmin && (
        <div className='space-y-1.5'>
          <div className='text-sm font-medium'>{m.cleanupExempt}</div>
          <Segmented
            value={exempt}
            onChange={onExempt}
            options={[
              { value: 'unchanged', label: m.batchPatchKeep },
              { value: 'exempt', label: m.batchPatchExemptOn },
              { value: 'normal', label: m.batchPatchExemptOff },
            ]}
          />
        </div>
      )}
    </div>
  )
}
