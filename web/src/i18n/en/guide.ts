import type { guide as zh } from '../zh-CN/guide'

export const guide = {
  title: 'Guide',
  description:
    'Plug the image host into your blog, notes and screenshot workflow. Addresses on this page are generated for this site and can be copied as they are.',
  sections: {
    quickStart: 'Quick start',
    curl: 'curl / scripts',
    picgo: 'PicGo / PicList',
    s3: 'S3-compatible API',
    urlFetch: 'Fetch from a URL',
    access: 'Links and resizing',
    errors: 'Upload error codes',
    webUpload: 'Upload from the admin UI',
  },
  step1Title: 'Check storage channels',
  step1Desc:
    'A local channel named local is built in, so uploads work without any setup. To use S3, R2 or other cloud storage, create a channel on the storage channels page (admin only).',
  step2Title: 'Issue an upload token',
  step2Desc:
    'On the upload tokens page, issue one named token per client (PicGo, scripts). The secret is shown only once; uploading from the admin UI needs no token.',
  step3Title: 'Start uploading',
  step3Desc:
    'Call the upload API from curl / PicGo with the token, or upload straight from the images page.',
  goTo: {
    channels: 'Storage channels',
    tokens: 'Upload tokens',
    images: 'Images',
  },
  curlIntro:
    'Anything that can send an HTTP request can upload; tokens are issued on the upload tokens page.',
  fields: {
    file: 'Required multipart file field; the format is detected from the content, and only JPEG / PNG / GIF / WebP are accepted',
    ttl: 'Optional lifetime in seconds; 0 or never means permanent. If omitted, your default expiry applies, otherwise the global default',
    exifPolicy:
      'Optional: strip (remove metadata), passthrough (keep as is) or spoof (replace with a fake camera, location and time); if omitted, the global default applies',
    private:
      'Optional; true stores the image as private (its public link does not open, and url in the response is a time-limited signed link); defaults to false',
    signedTtl:
      'Optional, private images only: validity in seconds (1 to 31536000) of the signed link in the response; defaults to 86400 (24 hours)',
    tags: 'Optional tags attached to the image; pass multiple tags form fields, up to 20 tags of 1 to 32 characters each',
    idempotencyKey:
      'Optional request header; retrying with the same key never creates a second image',
  },
  response: 'Success response (200)',
  picgoIntro:
    'Use the "advanced custom" uploader in PicList or the web-uploader plugin for PicGo, and fill in the fields below:',
  picgo: {
    apiUrl: 'API URL',
    method: 'Method',
    fileField: 'POST field name',
    headers: 'Custom headers',
    jsonPath: 'URL path in the response (JSON path)',
  },
  baseUrlNote:
    'The returned url is absolute: it uses the public site address when one is set, otherwise the request host. If you serve through a reverse proxy or CDN whose public domain differs from the request host, set the public site address (base_url) under Settings → Runtime settings.',
  s3Intro:
    'This site also provides an S3-compatible API: the built-in "AWS S3" uploader in PicList and PicGo with the s3 plugin both work, and Typora uploads through PicGo. On the upload tokens page, open "S3 client settings" for a token and copy the values into the client.',
  s3: {
    credentials: 'Credentials',
    credentialsDesc:
      'The access key is the token prefix and the secret is derived from the master key; both can be viewed again in the admin UI. Revoking the token also invalidates its S3 credential',
    bucket: 'Bucket / region',
    bucketDesc:
      'This site has no buckets or regions; use the defaults shown in the dialog',
    style: 'Addressing style',
    styleDesc:
      'Path style is required; turn it on if the client has such a switch',
    urls: 'Image URLs',
    urlsDesc:
      'Built from the "custom domain" shown in the dialog, in the form /o/<user id>/<object key>',
    ops: 'Supported operations',
    opsDesc:
      'PutObject, HeadBucket, HeadObject, GetObject, DeleteObject; listing objects, multipart upload and ACLs are not supported',
  },
  s3Note:
    'Uploading to the same object key again overwrites it in S3 terms: the key points at the new image, the old image is not deleted, and its short link keeps working.',
  urlFetchIntro:
    'Submit an image URL and the server downloads and stores it, which is useful for moving images over from other image hosts. "Fetch from URL" in the upload dialog on the images page does the same.',
  urlFetchFields: {
    url: 'Required image URL, http / https only',
    fileName: 'Optional, overrides the file name inferred from the URL',
    ttlAndExif: 'Optional ttl and exif_policy, same as the form upload',
    privacy:
      'Optional boolean private and seconds signed_ttl, same as the form upload',
    tags: 'Optional array of strings; up to 20 tags of 1 to 32 characters each',
  },
  urlFetchWarnTitle: 'Public http / https addresses only',
  urlFetchWarnDesc:
    'Requests to private, loopback or cloud metadata addresses are rejected, and every hop of a redirect is checked.',
  accessIntro:
    'Every image has a short link; images uploaded through an S3 client also get an alias by object key. Both point at the same image.',
  access: {
    shortLink: 'Short link',
    shortLinkDesc:
      'The url in the upload response; stops working as soon as the image is deleted or expires',
    alias: 'Object key alias',
    aliasDesc:
      '/o/<user id>/<object key>; links generated by S3 clients work as they are',
    width: 'Resizing',
    widthDesc:
      'Append ?w=400 to resize by width; allowed widths are the "Width tiers" (process_widths) under Settings → Runtime settings, and other widths return 400',
    format: 'Format',
    formatDesc:
      'Without format, the Accept request header decides, so browsers usually get WebP; ?format=webp / jpeg / png picks one explicitly',
  },
  errorCols: {
    code: 'Status',
    meaning: 'Meaning',
    advice: 'What to do',
  },
  errorRows: {
    400: {
      meaning:
        'Bad request: file field missing, image content unreadable, invalid ttl / exif_policy',
      advice: 'Check the form fields and value formats',
    },
    401: {
      meaning: 'Token invalid, revoked or expired, or its user is disabled',
      advice: 'Issue or rotate the token on the upload tokens page',
    },
    403: {
      meaning: 'Token lacks upload permission, or the storage quota is full',
      advice:
        'When the quota is full, delete images you no longer need or ask an administrator to raise it',
    },
    413: {
      meaning: 'File exceeds the per-image size limit',
      advice:
        'Compress and retry, or ask an administrator to raise "Max image size" (max_upload_mb)',
    },
    415: {
      meaning: 'Unsupported file type',
      advice:
        'Only jpeg / png / gif / webp, detected from content rather than the extension',
    },
    422: {
      meaning: 'Image resolution exceeds the pixel budget',
      advice: 'Downscale and retry',
    },
    429: {
      meaning: 'Too many uploads, or the upload concurrency limit is reached',
      advice:
        'Wait the number of seconds in the Retry-After header, then retry',
    },
    503: {
      meaning: 'Storage channel temporarily unavailable',
      advice:
        'Retry later; if it persists, check channel health on the channels page',
    },
  },
  webUploadIntro:
    'Click "Upload" on the images page to upload with your signed-in account, no token needed. Each uploaded image’s link can be copied right away.',
} satisfies typeof zh
