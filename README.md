# Ciel Backend

The Go service provides Listen Together, accounts, device codes, presence, and the Canvas API.

## Development

Run `go build ./...`, `go vet ./...`, and `go test ./...` with the Go version in `go.mod`.
The service listens on `PORT` (default 8000). Canvas returns 503 until R2 is configured.

## Canvas storage

Create a private Cloudflare R2 bucket and an R2 API token scoped to read and write that bucket. Set these environment variables on the backend host.

| Variable | Value |
| --- | --- |
| `CANVAS_R2_ACCOUNT_ID` | Cloudflare account ID |
| `CANVAS_R2_BUCKET` | Bucket name |
| `CANVAS_R2_ACCESS_KEY_ID` | R2 S3 access key ID |
| `CANVAS_R2_SECRET_ACCESS_KEY` | R2 S3 secret access key |
| `CANVAS_MAINTAINER_CODE` | Strong random code required to replace an existing canvas |
| `CANVAS_PUBLIC_ORIGIN` | Public HTTPS origin, defaults to `https://listen.ciel.party` |

Keep credentials and the maintainer code in the host's secret configuration. The Render blueprint lists the variables. For a systemd deployment, use a protected environment file through a service drop-in. Configure the public hostname to reach the Go service through HTTPS. The Caddy deployment files provide one option.

## Canvas API

### Upload

`POST /canvas` accepts multipart form data from `https://canvas.ciel.party`.

| Field | Value |
| --- | --- |
| `link` | Ciel, YouTube Music, or YouTube music link |
| `video` | MP4 with a video track, up to 10 MiB |
| `rights` | `yes` to confirm permission to share |
| `title`, `artist` | Optional display metadata |
| `passcode` | Maintainer code when replacing an existing canvas |

A successful response contains `replaced`, `kind`, `id`, and `url`. New entries are public immediately. Existing entries can only be replaced with the configured code. The API validates the MP4 container and video track without decoding the video. Uploads are rate limited per client IP. Configure trusted proxy handling only behind a trusted reverse proxy.

### Read

- `GET /canvas.json` returns `items` and, when more results are available, `next_cursor`. Pass that value as the `cursor` query parameter to continue. The optional `limit` is 1–100.
- Each item contains `kind`, `id`, `title`, `song`, `artist`, `album`, and `url`. Display fields may be empty when the uploader omitted metadata.
- `GET /canvas/{kind}/{id}.mp4` serves the video. Range requests and `If-None-Match` are supported. `HEAD` returns object headers.

Kinds are `song`, `artist`, `album`, and `playlist`. The target ID is derived from the submitted link. Clients can use the target URL directly when they know the ID. Ciel clients must be configured to use this API for community canvases.
