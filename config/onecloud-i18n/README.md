# OneCloud image translations

`translations.tar.gz` is the official frontend v4.2.9 language source asset,
matching the pinned frontend's package version. Its immutable bytes, origin and
license are recorded in `provenance.json`. It contains 22 translated locales;
the frontend checkout supplies English. No Crowdin account or network fallback
is required to prepare translations.

`overrides/` supplies English and Simplified Chinese text for this fork's
transcoding settings and local hardware thumbnail options. Other locales retain
the frontend's existing English fallback for new keys.

`scripts/prepare-onecloud-i18n.py` verifies and installs these inputs into a fresh
frontend source tree. The frontend's `scripts/i18n.mjs` then fills missing files
and generates dictionary entries. The published frontend source archive contains
the exact prepared sources, including all locale files and `I18N_PROVENANCE.json`.

To update translations, select an explicit official release, review its locale
data, replace the archive and update every recorded digest/count. Builds reject
missing locales, invalid dictionaries and changed archive bytes. Keep the
upstream license alongside the source input.
