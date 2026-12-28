# Changelog

All notable changes to Grantvera are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-28

### Added

- The notice that the Grants.gov API terms ask for, on the page and in the MCP server instructions.

### Changed

- The MCP tool descriptions only state what each tool returns and what its limits are. They no longer tell Claude how to present the results.
- An MCP call waits up to 10 seconds for a free slot instead of 3, so several searches started at once are less likely to fail as busy.

### Fixed

- The agency filter for open grants finds the opportunities of a department's sub-agencies. HHS, DOD, DOE and USDA returned nothing before.
- A closing date filter checks every open opportunity that matches the keyword, not only the newest rows.
- README: a logged CLI error can repeat the NSF request URL with the keyword.

## 2026-12-22

### Changed

- The daily limit message says when the limit resets and that all Pubvera apps share it.
- Other refused requests show the server's message under "Not available".

### Fixed

- The image build no longer reuses a cached package layer, so security fixes such as busybox 1.37.0-r35 are installed.

### Removed

- Texts about plans and upgrades: Pubvera is free.
