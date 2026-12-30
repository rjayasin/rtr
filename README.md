# rtr

[![CI](https://github.com/rjayasin/rtr/actions/workflows/ci.yml/badge.svg)](https://github.com/rjayasin/rtr/actions/workflows/ci.yml)

A TUI for remote file browsing and rsync transfers. Browse remote hosts over
SFTP and download or upload files with `rsync`. The `rsync` command and its
flags are configurable. Transfers run in the background, so you can keep
browsing while they finish.

![rtr browsing a NAS with the local pane open and transfers running](docs/screenshot.png)

## Install

rtr needs `rsync` and `ssh` on your `PATH`.

Download a prebuilt binary for your OS/arch from the
[latest release](https://github.com/rjayasin/rtr/releases/latest), or build from
source (requires Go 1.26.5+):

```sh
go install github.com/rjayasin/rtr@latest
# or, from a clone:
make build && ./rtr
```

## Usage

```sh
rtr                      # launch the TUI
rtr config               # open the config file in $EDITOR (creating it if needed)
rtr --config-path        # print where the config lives
rtr update               # update to the latest release
rtr version              # print the version
```

### Keys

| Screen     | Keys |
|------------|------|
| Bookmarks  | `↑/↓` move<br>`enter` connect<br>`esc` cancel connecting<br>`n` new<br>`e` edit<br>`d` delete (asks first)<br>`tab` focus transfers<br>`?` show all keys (`esc` closes them)<br>`q` quit |
| Browser    | `↑/↓` move<br>`→` open dir<br>`←` up<br>`x`/`space` select (checkboxes appear once something is selected)<br>`a` all<br>`c` clear<br>`/` search<br>`l` toggle local pane<br>`L` swap the remote and local panes<br>`h` toggle stacking the panes on top of each other (they start stacked in windows under 80 columns)<br>`~` toggle compare<br>`t` sort by time (toggle newest/oldest)<br>`n` sort by name (toggle A→Z/Z→A)<br>`s` sort by size (toggle largest/smallest; directories go last)<br>`.` toggle hidden files<br>`enter` download (or upload, from the local pane)<br>`tab`/`shift+tab` switch pane (forward/back)<br>`?` show all keys (`esc` closes them)<br>`r` refresh (or reconnect after the connection drops)<br>`esc` clear the filter, then the selection; then, in the remote pane, disconnect |
| Search (`/`) | type to filter by name (case-insensitive, matches anywhere)<br>`enter` accept and return to the list<br>`esc` clear |
| Compare (`~`) | with the local pane open, dims files that exist in **both** panes and moves them to the bottom of each pane, below the files that exist in only one; each group keeps the pane's sort order |
| Transfers (`tab`) | `↑/↓` select<br>`c` cancel highlighted<br>`r` retry a failed transfer<br>`x` clear finished<br>`tab`/`esc` back |

rtr records in-progress downloads and uploads in `transfers.json`, next to the
config file. If you quit or rtr is interrupted, it resumes them on the next
launch. Transfers that finished in the meantime are shown as done.

## Configuration

The config file is `$XDG_CONFIG_HOME/rtr/config.toml` (default
`~/.config/rtr/config.toml`). rtr creates it on first run and saves bookmarks
you add in the UI to it.

```toml
[rsync]
  binary = "rsync"
  flags  = ["-a", "-z", "--partial", "--human-readable"]
  extra_args = ["--exclude", ".DS_Store"]   # appended verbatim

[[bookmarks]]
  name        = "nas"
  user        = "me"
  host        = "nas.local"
  port        = 2222
  remote_path = "/volume1/media"            # starting directory when browsing
  identity    = "~/.ssh/id_ed25519"         # optional
  jump_host   = "me@bastion:22"             # optional ProxyJump

[[bookmarks]]
  name      = "box"
  ssh_alias = "box"   # take everything from this Host in ~/.ssh/config
```

Hosts and jump hosts are looked up in `~/.ssh/config` by `ssh` itself, so
`HostName`, `ProxyJump`, `Match` and `Include` all apply. Settings in the bookmark
take precedence.

For authentication, rtr tries the identity files `ssh` would use, then the keys in
`ssh-agent`. It checks host keys against `~/.ssh/known_hosts`: it trusts an unknown
host the first time you connect and rejects a host whose key has changed.

## Updating

If you installed a release binary, rtr can replace itself with the latest
release:

```sh
rtr update    # fetch the latest release and replace the running binary
```

At startup, rtr checks for a newer release and shows a notice on the bookmarks
screen if there is one. Set `RTR_NO_UPDATE_CHECK=1` to turn the check off.
Builds from source never show the notice, because their version isn't a release
number; run `rtr update` to switch to the latest release.

## Development

```sh
make          # compile and launch rtr
make test     # run the test suite
make vet      # run go vet
make fmt      # format all Go sources
make screenshot  # re-render docs/screenshot.png (fabricated data; needs Chrome)
```

### Releases

Every push to `main` publishes a release. The release workflow picks the new
version from the [Conventional Commit](https://www.conventionalcommits.org)
prefixes since the last tag: `feat:` bumps the minor version, `fix:` bumps the
patch version, and a `!` after the type (e.g. `feat!:`) or a `BREAKING CHANGE:`
footer bumps the major version. Commits without a recognized prefix get a patch
release.

## Why does this project exist
I wanted the ease of navigation you get from an SFTP browser with the speed of rsync. 

## License

MIT. See [LICENSE](LICENSE).
