## Photo Copy

> [!NOTE]
> This project is not in active development, but it may get updated occasionally. If you run into a problem, feel free to create an issue or PR and I will look into it.

Copy and backup your photos and videos.<br>
Copy between Google Photos, Flickr, AWS S3, and local directories.<br>
<a href="https://github.com/bdeitte/photo-copy/actions/workflows/ci.yml"><img src="https://github.com/bdeitte/photo-copy/actions/workflows/ci.yml/badge.svg" alt="CI"></a>

photo-copy transfers photos and videos between Google Photos, Flickr, AWS S3, and local directories. It handles the download, upload, and metadata. Use it to:
- **Back up** your photo library to a local drive or AWS S3
- **Move photos** between services (Flickr to Google Photos, Flickr to S3, etc.)
- **Consolidate** scattered photos from multiple services into one place

photo-copy transfers files and embedded metadata (dates, titles, descriptions, tags). It does not currently transfer albums, collections, comments, or favorites — just the photos and videos themselves.

## Quick Start

:warning: Google Photos, Flickr, and S3 support are fairly well-tested and have been used by me, but they don't support albums. iCloud support is in here too, but it hasn't been tested.

Requires Go 1.26+. Build the binary first:
```bash
# Or setup.bat on Windows
./setup.sh
```

### Back up your photos

Download your library to a local directory or S3 for safekeeping.

```bash
# Initial configuration of flickr
./photo-copy config flickr
# Download all Flickr photos to a local directory
./photo-copy flickr download ~/flickr-backup

# Initial configuration of S3
./photo-copy config s3
# Back up local photos to S3 Glacier Deep Archive
./photo-copy s3 upload ~/photos my-bucket/photos/
```

When you run a config command, all credentials are saved to `~/.config/photo-copy/` (override with `PHOTO_COPY_CONFIG_DIR`).

### Move photos between services

Download from one service, then upload to another. photo-copy uses a local directory as the intermediate step — there is no direct service-to-service transfer. Configure each service first (see service sections below).

```bash
./photo-copy config flickr
./photo-copy config google

# Flickr → Google Photos
./photo-copy flickr download ~/flickr-photos
./photo-copy google upload ~/flickr-photos

./photo-copy config s3

# Google Takeout → S3
./photo-copy google download ~/takeout-zips ~/google-photos
./photo-copy s3 upload ~/google-photos my-bucket/photos/
```

### Dates and duplicates

Dates on old photos are not always accurate across services. photo-copy reads EXIF data, MP4 container metadata, and service API dates to set the best available timestamp, but some photos — especially older ones — may still have wrong dates.

Duplicates can happen when downloading from one service and uploading to another, even with identical files. Each photo service handles deduplication differently, and their behavior changes over time. Use `--date-range` to transfer in smaller batches and reduce the chance of duplicates building up across repeated runs.

## Flickr

Configure credentials:

```bash
./photo-copy config flickr    # Flickr API key + OAuth
```

Download and upload:

```bash
# Download all photos
./photo-copy flickr download ~/flickr-photos

# Download only photos taken in 2023
./photo-copy flickr download --date-range 2023-01-01:2023-12-31 ~/flickr-photos

# Download the first 100 photos
./photo-copy flickr download --limit 100 ~/flickr-photos

# Upload local photos
./photo-copy flickr upload ~/photos

# Upload only photos from 2020 onward, limit to 500
./photo-copy flickr upload --date-range 2020-01-01: --limit 500 ~/photos
```

## Google Photos

The Google Photos API only allows access to photos the app itself uploaded. Downloading your full library requires Google Takeout — a manual zip export from Google.

Configure credentials (needed for upload only, not Takeout download):

```bash
./photo-copy config google
```

Upload:

```bash
# Upload local photos
./photo-copy google upload ~/photos

# Upload only photos taken before 2024, limit to 1000
./photo-copy google upload --date-range :2023-12-31 --limit 1000 ~/photos
```

Download via Google Takeout:

```bash
# Export your library via Google Takeout, then point at the zip directory
./photo-copy google download ~/takeout-zips ~/google-photos
```

**Google Takeout details:**
- **Album preservation** — Files in album folders are extracted into subdirectories (e.g., `Trip to Paris/photo.jpg`). Files in year folders (`Photos from 2022`) go to the output root.
- **Complete exports only** — Put all zip parts of an export in one directory, and check that you have as many parts as Google lists for the export. The summary warns about a part that is missing before one that is present, but it cannot tell that the last parts are missing. It also warns about `.tgz` files and photos outside the `Google Photos` folder. Exports in other languages can use another folder name, which is not supported.
- **Deduplication** — Photos in both an album folder and a year folder are extracted once (album copy kept) if the name and contents are the same. Photos in multiple albums are kept in all.
- **Metadata embedding** — Title, description, and creation date from JSON sidecar files are embedded as XMP metadata into JPEG and MP4/MOV files. File system timestamps are set from the photo's taken date.
- **`--no-metadata`** — Leave extracted files unmodified: skip XMP embedding, container timestamp updates, and filesystem timestamp restoration.

## S3

Uploads default to Glacier Deep Archive — inexpensive long-term storage, but restoring files takes hours. Use `--storage-class` to change (e.g., `STANDARD`, `GLACIER`).

Configure credentials:

```bash
./photo-copy config s3
```

Upload and download:

```bash
# Upload to S3
./photo-copy s3 upload ~/photos my-bucket/photos/

# Upload using full URL
./photo-copy s3 upload ~/photos https://my-bucket.s3.us-west-2.amazonaws.com/photos/

# Upload with standard storage class
./photo-copy s3 upload ~/photos my-bucket/photos/ --storage-class STANDARD

# Upload only files modified in 2023, limit to 200
./photo-copy s3 upload --date-range 2023-01-01:2023-12-31 --limit 200 ~/photos my-bucket/photos/

# Download from S3
./photo-copy s3 download my-bucket/photos/ ~/photos

# Download using full S3 URL
./photo-copy s3 download https://my-bucket.s3.us-west-2.amazonaws.com/photos/ ~/photos

# Download only files modified since 2024
./photo-copy s3 download --date-range 2024-01-01: my-bucket/photos/ ~/photos
```

**Files that already exist:** An upload or download never replaces a file that has the same name but different contents. Such files are listed as failed, and the command ends with an error after the other files are copied. To replace them, for example to update a backup with edited photos, add `--overwrite`:

```bash
./photo-copy s3 upload --overwrite ~/photos my-bucket/photos/
```

If the bucket does not exist, rclone creates it, so check the name before the first upload.

**Glacier/Deep Archive downloads:** Files in Glacier or Deep Archive require two steps. The first run initiates a Bulk restore (5-12 hours). Re-run the same command after restore completes to download. Files already restored or in Standard storage download immediately. Already-downloaded files are skipped.

```bash
# First run initiates restore
./photo-copy s3 download my-bucket/photos/ ~/photos

# Re-run after a few hours to download restored files
./photo-copy s3 download my-bucket/photos/ ~/photos
```

## iCloud Photos

Download works on all platforms. Upload requires macOS with Photos.app and iCloud Photos sync enabled. Note that iCloud support is untested against a real account, so be careful here!

Configure credentials (needed for download only):

```bash
./photo-copy config icloud
```

Download and upload:

```bash
# Download all photos
./photo-copy icloud download ~/icloud-photos

# Download the 50 most recently uploaded photos
./photo-copy icloud download --limit 50 ~/icloud-photos

# Upload local photos (macOS only — imports into Photos.app)
./photo-copy icloud upload ~/photos

# Upload only photos from 2022-2023
./photo-copy icloud upload --date-range 2022-01-01:2023-12-31 ~/photos
```

**iCloud download notes:**
- Requires Apple ID with 2FA. Run `photo-copy config icloud` to authenticate.
- Session cookies expire approximately every 2 months — re-run config to re-authenticate.
- Advanced Data Protection must be disabled.
- icloudpd bundled for Linux and macOS (amd64 and arm64), and Windows amd64. Other platforms: `pipx install icloudpd`.

**iCloud upload notes:**
- No config needed — imports directly into Photos.app via osxphotos. If iCloud Photos sync is enabled, files upload to iCloud automatically.
- `--no-metadata` has no effect on iCloud commands.
- osxphotos bundled for macOS ARM64 only. Intel Macs: `pipx install osxphotos`.

## Features

### Service capabilities

| Service | Download | Upload | Config required | Platform limits |
|---------|----------|--------|-----------------|-----------------|
| Flickr | Yes | Yes | Yes | — |
| Google Photos | Yes, through Takeout import | Yes | Upload only | 10,000 uploads/day |
| S3 | Yes | Yes | Yes | — |
| iCloud | Yes | macOS only | Download only | Upload requires Photos.app |


### Resumable transfers

All transfers are resumable — re-running the same command picks up where it left off:

- **Flickr downloads** — A `transfer.log` in the output directory tracks downloaded files. Already-downloaded files are skipped. If Flickr does not provide the original, the largest available size is saved, marked `reduced` in the log and reported in the summary. Later runs check these files again and replace them if the original becomes available. A still image saved in place of a video is also replaced if any version of the video becomes available, and a reduced file that is missing from the directory is downloaded again.
- **Google Photos uploads** — An upload log tracks completed uploads by relative path and SHA-256 checksum. Each run reads the logged files again, and uploads a file again if its contents changed. Log entries from earlier versions have no checksum: with a path and size, only a change of size is noticed, and with only a path, no change is noticed. To upload such a file again, remove its line from `.photo-copy-upload.log`.
- **Google Takeout imports** — An import log tracks extracted files by folder, name and checksum.
- **S3** — Handled by rclone, which compares source and destination and only transfers missing files. Changed files are reported as failed unless you use `--overwrite`.
- **iCloud downloads** — Handled by icloudpd, which skips files already in the output directory. Files are saved in year/month/day folders.
- **iCloud uploads** — Each run checks all files again. osxphotos skips files that are already in the Photos library (`--skip-dups`). A file counts as already there if its contents match a library item, or if its name and size both match one, so a different photo with the same name and size is skipped too. For Live Photos and RAW+JPEG pairs, osxphotos checks only the first file and skips the whole pair if it matches. The report lists each skipped file with the item it matched, and marks files that were not checked. To add a missing file, import it in Photos.app.

Failed files are not marked as completed, so re-running retries them automatically.

**Duplicates in resumable transfers:** Resumable transfers skip files completed in the current run. Flickr and Google Photos uploads do not check whether a file already exists in the service — re-uploading the same files creates duplicates. S3 avoids this via rclone's file comparison. iCloud uploads skip files that match an item in the Photos library by contents, or by name and size. Google Takeout import renames on filename collision (e.g., `photo_1.jpg`).

### Rate limiting and retry

- **Flickr** — Requests throttled to stay under 3,600/hour. The interval adapts: doubles on HTTP 429, gradually decreases on success. 429 responses retry indefinitely with exponential backoff capped at 5 minutes. 5xx errors retry up to 7 times. Both honor `Retry-After` headers.
- **Flickr uploads** — Continue past individual failures. 10 consecutive failures, such as after reaching the upload limit, abort the transfer. The error names the first of these files, so you can continue from there.
- **Google Photos** — 10,000 uploads/day limit. Transfers are capped at 10,000, and the summary says how many files are left — re-run the next day.

### Filtering options

- `--date-range YYYY-MM-DD:YYYY-MM-DD` — Only process files in the date range. Either side can be omitted (e.g., `2020-01-01:` for 2020 onward).
- `--limit N` — Only process the first N files. iCloud uploads can go slightly over the limit to keep the image and video of a Live Photo together. For iCloud downloads, this maps to icloudpd's `--recent` flag (N most recently uploaded).

**Date sources by command:**
- **Flickr download**: `date_taken` (preferred) or `date_upload` from the API.
- **Flickr/Google/iCloud upload**: EXIF DateTimeOriginal (JPEG, read as local time) or MP4 creation time, falling back to file modification time.
- **S3**: rclone `--min-age`/`--max-age` — filters by file modification time, not embedded metadata.
- **iCloud download**: icloudpd's date filtering (photo creation date from iCloud). `--limit` selects the N most recently uploaded.

### Media metadata preservation

Flickr and Google Takeout downloads preserve original dates and embed metadata.

**Flickr downloads:**
- Video files get dates written into MP4/QuickTime container metadata plus file system modification time. Photo files get file system modification time set. Uses `date_taken` when available, falls back to `date_upload`, which does not replace a date that is already in an original video.
- Title, description, and tags embedded as XMP (Dublin Core) into JPEG and MP4/MOV files. HTML in descriptions is stripped to plain text.

**Google Takeout downloads:**
- Dates from JSON sidecar `photoTakenTime` set as file system modification times. MP4/MOV files also get container metadata updated. Falls back to the zip entry timestamp, which does not replace a date that is already in a video.
- Title and description from JSON sidecars embedded as XMP into JPEG and MP4/MOV files.

`--no-metadata` leaves downloaded files unmodified during Flickr and Google Takeout downloads — skips XMP embedding, container timestamp updates, and filesystem timestamp restoration.

Existing metadata stays in the file. Title, description and tags from the service replace those fields, and everything else, such as ratings and panorama data, is kept. If some metadata cannot be added, for example because the structure of the file or its existing metadata cannot be read, the photo or video itself is still complete, and the summary lists the file. Other changes, such as the date of a video, can still have been made.

### Supported file types

Uploads include these file types, and the summary counts the files of other types that were left out:

- Photos: `.jpg` `.jpeg` `.jpe` `.jfif` `.png` `.gif` `.tif` `.tiff` `.bmp` `.heic` `.heif` `.avif` `.webp` `.jxl`
- Videos: `.mp4` `.mov` `.m4v` `.avi` `.mkv` `.webm` `.wmv` `.mpg` `.mpeg` `.mts` `.m2ts` `.3gp` `.3g2`
- Camera RAW, except for Flickr, which does not accept it: `.dng` `.cr2` `.cr3` `.crw` `.nef` `.nrw` `.arw` `.sr2` `.srf` `.raf` `.rw2` `.orf` `.pef` `.srw` `.x3f` `.rwl` `.3fr` `.iiq` `.gpr` `.raw`

A service can still reject a type from this list. Such files are listed as failed. S3 downloads use the same list, but do not report other files in the bucket. Edits saved in separate files (`.xmp`, `.aae`) are not copied.

### Subdirectory support

All upload commands recursively scan subdirectories. Linked subdirectories are not scanned, and are listed in the summary. S3 preserves the subdirectory structure in the upload path. Google Takeout downloads preserve album folder structure as subdirectories.

### Transfer summary and validation

Every transfer prints a summary and writes a report file: file counts (succeeded, skipped, failed), total size, elapsed time, and any errors. Transfers that stop early also report the files processed so far, with the reason they stopped.

Validation checks after transfer:
- **Count verification** — Expected vs actual file counts.
- **Zero-size detection** — Scans for empty files after downloads, including subdirectories.
- **Log consistency** (Flickr) — Verifies transfer.log entries have corresponding files on disk.

Report files are written to the transfer directory as `photo-copy-report-{service}-{operation}-{timestamp}.txt`.

### Debug mode

Add `--debug` to any command for verbose logging:

```bash
./photo-copy flickr download ~/photos --debug
```

## Organizing your photos

photo-copy handles transfers. For browsing, organizing, and verifying dates on your local files, try out these tools:

- **[PhotoPrism](https://www.photoprism.app/)** — Self-hosted photo management
- **[Immich](https://immich.app/)** — Self-hosted photo management
- **[digiKam](https://www.digikam.org/)** — Desktop photo management
- **[Darktable](https://www.darktable.org/)** — Photo workflow and raw processing

## Development

See [CONTRIBUTING.md](CONTRIBUTING.md) for development setup, linting, testing, and integration test instructions.

## Acknowledgments

photo-copy relies on these open-source tools for parts of upload and download:

- **[rclone](https://rclone.org/)** — S3 uploads and downloads
- **[icloudpd](https://github.com/icloud-photos-downloader/icloud_photos_downloader)** — iCloud Photos downloads
- **[osxphotos](https://github.com/RhetTbull/osxphotos)** — iCloud Photos uploads on macOS

