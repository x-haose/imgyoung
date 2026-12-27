-- name: CreateImage :exec
INSERT INTO images (id, blob_id, user_id, token_id, file_name, object_key, expire_at, ttl_seconds, private)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetImageIDByObjectKey :one
SELECT id
FROM images
WHERE user_id = @user_id AND object_key = @object_key;

-- name: ClearObjectKey :execrows
UPDATE images
SET object_key = NULL
WHERE user_id = @user_id AND object_key = @object_key;

-- name: GetImageBlob :one
SELECT i.id, i.file_name, i.blob_id, i.created_at, i.private, i.sign_epoch, b.storage_key, b.mime, b.size, b.sha256
FROM images i
JOIN blobs b ON b.id = i.blob_id
WHERE i.id = @id
  AND (i.expire_at IS NULL OR i.expire_at > CAST(@now AS TEXT));

-- name: GetImageBlobID :one
SELECT blob_id
FROM images
WHERE id = ?;

-- name: ListExpiredImages :many
SELECT id, blob_id
FROM images
WHERE expire_at IS NOT NULL AND expire_at < ?
ORDER BY expire_at
LIMIT ?;

-- name: DeleteImage :one
DELETE FROM images
WHERE id = ?
RETURNING blob_id;

-- name: TouchImageAccess :exec
UPDATE images
SET last_public_access_at = ?, pending_cleanup = 0, access_count = access_count + 1
WHERE id = ?;

-- name: LabelColdImages :execrows
UPDATE images
SET pending_cleanup = 1
WHERE pending_cleanup = 0
  AND cleanup_exempt = 0
  AND COALESCE(last_public_access_at, created_at) < ?;

-- name: RepointImages :execrows
UPDATE images
SET blob_id = ?
WHERE blob_id = ?;

-- name: ListImagesAdmin :many
SELECT i.id, i.user_id, u.name AS user_name, i.token_id, t.name AS token_name, i.file_name,
       i.expire_at, i.ttl_seconds, i.last_public_access_at, i.access_count,
       i.pending_cleanup, i.cleanup_exempt, i.private, i.created_at,
       CAST(COALESCE((SELECT json_group_array(n)
                      FROM (SELECT tg.name AS n
                            FROM image_tags it
                            JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id
                            ORDER BY tg.name)), '[]') AS TEXT) AS tags,
       b.mime, b.size, b.width, b.height, b.sha256, b.ref_count
FROM images i
JOIN blobs b ON b.id = i.blob_id
JOIN users u ON u.id = i.user_id
LEFT JOIN tokens t ON t.id = i.token_id
WHERE (@user_id = '' OR i.user_id = @user_id)
  AND (@token_id = 0 OR i.token_id = @token_id)
  AND (@search = '' OR like('%' || @search || '%', i.id, '\') != 0 OR like('%' || @search || '%', i.file_name, '\') != 0)
  AND (@since = '' OR i.created_at >= @since)
  AND (@until = '' OR i.created_at < @until)
  AND (@exempt = 0 OR i.cleanup_exempt = 1)
  AND (@private_filter < 0 OR i.private = @private_filter)
  AND (@tag = '' OR EXISTS (SELECT 1 FROM image_tags it JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id AND tg.name = @tag))
ORDER BY i.created_at DESC, i.id DESC
LIMIT @page_limit OFFSET @page_offset;

-- name: ListImagesAdminBySize :many
SELECT i.id, i.user_id, u.name AS user_name, i.token_id, t.name AS token_name, i.file_name,
       i.expire_at, i.ttl_seconds, i.last_public_access_at, i.access_count,
       i.pending_cleanup, i.cleanup_exempt, i.private, i.created_at,
       CAST(COALESCE((SELECT json_group_array(n)
                      FROM (SELECT tg.name AS n
                            FROM image_tags it
                            JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id
                            ORDER BY tg.name)), '[]') AS TEXT) AS tags,
       b.mime, b.size, b.width, b.height, b.sha256, b.ref_count
FROM images i
JOIN blobs b ON b.id = i.blob_id
JOIN users u ON u.id = i.user_id
LEFT JOIN tokens t ON t.id = i.token_id
WHERE (@user_id = '' OR i.user_id = @user_id)
  AND (@token_id = 0 OR i.token_id = @token_id)
  AND (@search = '' OR like('%' || @search || '%', i.id, '\') != 0 OR like('%' || @search || '%', i.file_name, '\') != 0)
  AND (@since = '' OR i.created_at >= @since)
  AND (@until = '' OR i.created_at < @until)
  AND (@exempt = 0 OR i.cleanup_exempt = 1)
  AND (@private_filter < 0 OR i.private = @private_filter)
  AND (@tag = '' OR EXISTS (SELECT 1 FROM image_tags it JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id AND tg.name = @tag))
ORDER BY b.size DESC, i.created_at DESC, i.id DESC
LIMIT @page_limit OFFSET @page_offset;

-- name: ListImagesAdminByAccess :many
SELECT i.id, i.user_id, u.name AS user_name, i.token_id, t.name AS token_name, i.file_name,
       i.expire_at, i.ttl_seconds, i.last_public_access_at, i.access_count,
       i.pending_cleanup, i.cleanup_exempt, i.private, i.created_at,
       CAST(COALESCE((SELECT json_group_array(n)
                      FROM (SELECT tg.name AS n
                            FROM image_tags it
                            JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id
                            ORDER BY tg.name)), '[]') AS TEXT) AS tags,
       b.mime, b.size, b.width, b.height, b.sha256, b.ref_count
FROM images i
JOIN blobs b ON b.id = i.blob_id
JOIN users u ON u.id = i.user_id
LEFT JOIN tokens t ON t.id = i.token_id
WHERE (@user_id = '' OR i.user_id = @user_id)
  AND (@token_id = 0 OR i.token_id = @token_id)
  AND (@search = '' OR like('%' || @search || '%', i.id, '\') != 0 OR like('%' || @search || '%', i.file_name, '\') != 0)
  AND (@since = '' OR i.created_at >= @since)
  AND (@until = '' OR i.created_at < @until)
  AND (@exempt = 0 OR i.cleanup_exempt = 1)
  AND (@private_filter < 0 OR i.private = @private_filter)
  AND (@tag = '' OR EXISTS (SELECT 1 FROM image_tags it JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id AND tg.name = @tag))
ORDER BY i.access_count DESC, i.id DESC
LIMIT @page_limit OFFSET @page_offset;

-- name: ListImagesAdminByExpiry :many
SELECT i.id, i.user_id, u.name AS user_name, i.token_id, t.name AS token_name, i.file_name,
       i.expire_at, i.ttl_seconds, i.last_public_access_at, i.access_count,
       i.pending_cleanup, i.cleanup_exempt, i.private, i.created_at,
       CAST(COALESCE((SELECT json_group_array(n)
                      FROM (SELECT tg.name AS n
                            FROM image_tags it
                            JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id
                            ORDER BY tg.name)), '[]') AS TEXT) AS tags,
       b.mime, b.size, b.width, b.height, b.sha256, b.ref_count
FROM images i
JOIN blobs b ON b.id = i.blob_id
JOIN users u ON u.id = i.user_id
LEFT JOIN tokens t ON t.id = i.token_id
WHERE (@user_id = '' OR i.user_id = @user_id)
  AND (@token_id = 0 OR i.token_id = @token_id)
  AND (@search = '' OR like('%' || @search || '%', i.id, '\') != 0 OR like('%' || @search || '%', i.file_name, '\') != 0)
  AND (@since = '' OR i.created_at >= @since)
  AND (@until = '' OR i.created_at < @until)
  AND (@exempt = 0 OR i.cleanup_exempt = 1)
  AND (@private_filter < 0 OR i.private = @private_filter)
  AND (@tag = '' OR EXISTS (SELECT 1 FROM image_tags it JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id AND tg.name = @tag))
ORDER BY i.expire_at IS NULL ASC, i.expire_at ASC, i.created_at DESC, i.id DESC
LIMIT @page_limit OFFSET @page_offset;

-- name: CountImagesAdmin :one
SELECT COUNT(*)
FROM images i
WHERE (@user_id = '' OR i.user_id = @user_id)
  AND (@token_id = 0 OR i.token_id = @token_id)
  AND (@search = '' OR like('%' || @search || '%', i.id, '\') != 0 OR like('%' || @search || '%', i.file_name, '\') != 0)
  AND (@since = '' OR i.created_at >= @since)
  AND (@until = '' OR i.created_at < @until)
  AND (@exempt = 0 OR i.cleanup_exempt = 1)
  AND (@private_filter < 0 OR i.private = @private_filter)
  AND (@tag = '' OR EXISTS (SELECT 1 FROM image_tags it JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id AND tg.name = @tag));

-- name: GetImageAdmin :one
SELECT i.id, i.user_id, u.name AS user_name, i.token_id, t.name AS token_name, i.file_name,
       i.expire_at, i.ttl_seconds, i.last_public_access_at, i.access_count,
       i.pending_cleanup, i.cleanup_exempt, i.private, i.created_at,
       CAST(COALESCE((SELECT json_group_array(n)
                      FROM (SELECT tg.name AS n
                            FROM image_tags it
                            JOIN tags tg ON tg.id = it.tag_id
                            WHERE it.image_id = i.id
                            ORDER BY tg.name)), '[]') AS TEXT) AS tags,
       b.mime, b.size, b.width, b.height, b.sha256, b.ref_count
FROM images i
JOIN blobs b ON b.id = i.blob_id
JOIN users u ON u.id = i.user_id
LEFT JOIN tokens t ON t.id = i.token_id
WHERE i.id = ?;

-- name: GetImageOwner :one
SELECT user_id
FROM images
WHERE id = ?;

-- name: CountImagesByUser :one
SELECT COUNT(*)
FROM images
WHERE user_id = ?;

-- name: ListPendingCleanupImages :many
SELECT i.id, i.user_id, i.file_name, i.last_public_access_at, i.created_at,
       b.mime, b.size, b.width, b.height
FROM images i
JOIN blobs b ON b.id = i.blob_id
WHERE i.pending_cleanup = 1
ORDER BY COALESCE(i.last_public_access_at, i.created_at)
LIMIT ? OFFSET ?;

-- name: CountPendingCleanupImages :one
SELECT COUNT(*)
FROM images
WHERE pending_cleanup = 1;

-- name: SetImageCleanupExempt :execrows
UPDATE images
SET cleanup_exempt = @exempt, pending_cleanup = 0
WHERE id = @id;

-- name: UpdateImageExpiry :execrows
UPDATE images
SET expire_at = @expire_at, ttl_seconds = @ttl_seconds
WHERE id = @id
  AND (expire_at IS NULL OR expire_at > CAST(@now AS TEXT));

-- name: RenewImagesTTL :execrows
UPDATE images
SET expire_at = datetime(CAST(@now AS TEXT), '+' || ttl_seconds || ' seconds')
WHERE id IN (sqlc.slice('ids'))
  AND expire_at IS NOT NULL
  AND expire_at > CAST(@now AS TEXT)
  AND ttl_seconds IS NOT NULL;

-- name: CountImages :one
SELECT COUNT(*)
FROM images;

-- name: AccessTotals :one
SELECT CAST(COALESCE(SUM(i.access_count), 0) AS INTEGER)          AS total_accesses,
       CAST(COALESCE(SUM(i.access_count * b.size), 0) AS INTEGER) AS traffic_bytes
FROM images i
JOIN blobs b ON b.id = i.blob_id;

-- name: TopAccessedImages :many
SELECT i.id, i.file_name, i.access_count, i.private, b.size
FROM images i
JOIN blobs b ON b.id = i.blob_id
WHERE i.access_count > 0
ORDER BY i.access_count DESC, i.id
LIMIT ?;

-- name: TotalStorageUsage :one
SELECT CAST(COALESCE(SUM(b.size), 0) AS INTEGER) AS bytes
FROM images i
JOIN blobs b ON b.id = i.blob_id;

-- name: ListImagesExport :many
SELECT id, blob_id, user_id, token_id, file_name, object_key, expire_at, ttl_seconds,
       last_public_access_at, access_count, pending_cleanup, cleanup_exempt, private, created_at
FROM images
ORDER BY created_at;

-- name: ImageExists :one
SELECT EXISTS (SELECT 1 FROM images WHERE id = ?);

-- name: GetImageSigning :one
SELECT private, sign_epoch
FROM images
WHERE id = ?;

-- name: SetImagePrivate :execrows
UPDATE images
SET sign_epoch = sign_epoch + (private <> @private),
    private = @private
WHERE id = @id;
