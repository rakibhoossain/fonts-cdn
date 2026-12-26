# AI Cart Self-Hosted Fonts (`https://cdn.hivezar.com/fonts`)

**Zero 3rd-party font CDN policy**: Every storefront font is downloaded ahead of time from Bunny Fonts into `.woff2` + `@font-face` CSS and served 100% from our own Cloudflare R2 bucket at **`https://cdn.hivezar.com/fonts/<slug>/font.css`**.

This folder manages **60 curated e-commerce font families** (including `Jost`, `Cormorant`, `Hind Siliguri`, `Noto Sans Bengali`, `Noto Sans Arabic`, and top Shopify/editorial fonts) with a Node.js font downloader and a **Go Cloudflare R2 uploader** (`main.go`) reading credentials from `fonts-cdn/.env`.

## 1. Setup Credentials

Copy `.env.example` to `.env` (gitignored) and fill in your R2 credentials:

```bash
cp fonts-cdn/.env.example fonts-cdn/.env
```

Keys supported in `fonts-cdn/.env`:
- `R2_ENDPOINT` (or `BUCKET_ENDPOINT`, or `R2_ACCOUNT_ID`)
- `R2_ACCESS_KEY_ID` (or `BUCKET_ACCESS_KEY`)
- `R2_SECRET_ACCESS_KEY` (or `BUCKET_SECRET_KEY`)
- `R2_BUCKET` (default `assets`, or `BUCKET_NAME`)
- `R2_REGION` (default `auto`)
- `R2_PREFIX` (default `fonts`)
- `CDN_BASE_URL` (default `https://cdn.hivezar.com/fonts`)

## 2. One-Command Download & Upload to R2

From the workspace root (`/Users/rakib/Projects/ai_cart_project`):

```bash
npm --prefix fonts-cdn run sync
```

Separate commands:

```bash
# Download fonts only (writes fonts-cdn/dist/fonts/)
npm --prefix fonts-cdn run download

# Upload existing dist/fonts/ to Cloudflare R2 via Go (skips unchanged files)
cd fonts-cdn && go run .
```

### Go Uploader Flags

```bash
cd fonts-cdn
go run . -dry-run                  # Preview uploads without modifying R2
go run . -force                    # Re-upload all files even if size & ETag match
go run . -workers=16               # Adjust parallel upload concurrency
go run . -env=.env                 # Load credentials from a custom .env path
go run . -verify=false             # Skip post-upload live CDN HEAD check
```

### Cache & Content-Type Headers
- `.woff2`: `font/woff2`, `Cache-Control: public, max-age=31536000, immutable`
- `font.css`: `text/css; charset=utf-8`, `Cache-Control: public, max-age=86400`
- `manifest.json`: `application/json; charset=utf-8`, `Cache-Control: public, max-age=86400`

> **CORS Requirement on Cloudflare R2**: Ensure the bucket backing `https://cdn.hivezar.com` allows `GET`/`HEAD` with `Access-Control-Allow-Origin: *` so cross-origin merchant storefronts can load `@font-face` `.woff2` files cleanly.
