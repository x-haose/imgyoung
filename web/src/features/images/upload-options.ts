import { type Messages, t } from '@/i18n'
import { toast } from 'sonner'
import { type ExifPolicy, type UploadOptions } from './data'
import { MAX_TAG_LENGTH, MAX_TAGS_PER_IMAGE, parseTags } from './tags'

export type TtlMode = 'default' | 'never' | 'custom'
export type ExifMode = 'default' | ExifPolicy

/** 有效期、EXIF 档位、私有开关与标签的表单草稿;'default' 档表示不指定,由服务端按用户与全局默认决定。 */
export interface OptionsDraft {
  ttlMode: TtlMode
  ttlHours: string // 自定义档的小时数,输入框原文
  exif: ExifMode
  private: boolean // 作为私有图保存
  tags: string // 逗号分隔的标签原文
}

export const defaultOptionsDraft: OptionsDraft = {
  ttlMode: 'default',
  ttlHours: '24',
  exif: 'default',
  private: false,
  tags: '',
}

/** 草稿转请求选项;自定义有效期或标签超出约束时就地提示并返回 null,不静默回退。 */
export function draftToOptions(
  draft: OptionsDraft,
  m: Messages['images']
): UploadOptions | null {
  const hours = Number(draft.ttlHours)
  if (draft.ttlMode === 'custom' && !(Number.isFinite(hours) && hours > 0)) {
    toast.warning(m.ttlCustomRequired)
    return null
  }
  const tags = parseTags(draft.tags)
  if (tags.length > MAX_TAGS_PER_IMAGE) {
    toast.warning(t(m.tagsTooMany, { max: MAX_TAGS_PER_IMAGE }))
    return null
  }
  if (tags.some((tag) => [...tag].length > MAX_TAG_LENGTH)) {
    toast.warning(t(m.tagTooLong, { max: MAX_TAG_LENGTH }))
    return null
  }
  return {
    ttl:
      draft.ttlMode === 'never'
        ? 'never'
        : draft.ttlMode === 'custom'
          ? String(Math.round(hours * 3600))
          : undefined,
    exif: draft.exif === 'default' ? undefined : draft.exif,
    private: draft.private || undefined,
    tags: tags.length > 0 ? tags : undefined,
  }
}
