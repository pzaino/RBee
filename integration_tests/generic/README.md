# Historical integration scripts

These scripts predate RBee authentication and the serial executor. They POST
anonymously to `http://localhost:3000/v1/rb` and do not assert native input
receipt. They are retained only as historical references and are not valid
acceptance tests for the current service.

Use the authenticated Go integration suite under `integration/` or the opt-in
native X11 fixture described in `docs/desktop.md` instead. Do not point these
scripts at a shared or third-party desktop.
