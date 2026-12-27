# New cosmetics without an Atlas restart

Pictures and models come from EVR-Runtime's `cosmetics.zip`. Atlas only decides who owns an item. It reads that from a folder
(`EVR_COSMETICS_DIR`, default `cosmetics` in the working directory) and takes changes up within 30 seconds, also for players in game.

| File | What |
|---|---|
| `items.json` | the new items and their unlock rule |
| `leagues/<league>.json` | where a league publishes its records, and its seasons and grand finals |
| `rosters/<league>.json` | who earned what, by Discord id. Atlas writes it for a league listed in `leagues` |
| `rosters/<league>.manual.json` | the same by hand, on top: people it missed, and `"removed"` for those who must not have it |
| `icons/<icon>.png` | the icon on the asset site, optional |

`docs/cosmetics-example` has the EML tags of seasons 1 to 5 and the EML league file. Rosters are private: never publish or commit them.

Unlock rules: `{"everyone": true}`; `{"league": "eml", "season": "1", "prestige": "champion"}`; or none, then managers give it on the asset site.
A champion also gets the finalist's and the player's item, a finalist the player's. Take an id off the roster and the item is gone.

EML: every 30 minutes Atlas reads the league database's spreadsheets (team joins and leaves, matches). In a team while it completed a
match of a season: `player`, forfeits and substitutes do not count. In a grand final's team on its day: `finalist` or `champion`. The
records do not say who of a team was on the disc. A new season and its grand final are taken from the league site's `settings.json`; what
`leagues/eml.json` says goes first. If the sheets can't be read, or would take the items from many players at once, the last roster stays.

The player does nothing: their Echo account is linked to their Discord account already, and that id has to be on the roster.

`EVR_COSMETICS_URL` (https, optional): an `items.json` published next to the packs, asked every 5 minutes. A new item then needs only the
CDN. Rosters never come from there. A list that names one of the game's own items, and any file with a mistake, is refused whole and
logged; the last good one stays.
