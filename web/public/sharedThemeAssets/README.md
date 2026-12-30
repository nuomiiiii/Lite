# Shared theme assets

Fallback files for third-party themes that reference the shared asset paths
`/assets/flags/{code}.svg` and `/assets/logo/os-*.svg` without shipping those
directories themselves.

- `logo/` is copied from [komari-web](https://github.com/komari-monitor/komari-web)
  `public/assets/logo` (MIT License, Copyright (c) 2025 Komari Monitor).
- Flags are served from the embedded system UI (`systemUI/dist/assets/flags`).
