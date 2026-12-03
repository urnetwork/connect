# Frogeye feed validation

On November 13, 2026 the official Frogeye lists contained 4,922 first-party
and 9,591 multiparty domains, below the historical 8,000/10,000 floors.
Both raw lists exactly matched the domain payloads of the corresponding
official hosts variants. Those variants declared the same output counts,
generation at `2026-11-09T00:00:50+01:00`, oldest records from November 8,
3,219,361 source subdomains and 2,843,950 source DNS records. This established
complete upstream output rather than a parser format failure. The reason for
the upstream count reduction was not independently established.

The operator approved recalibrating the floors to 4,000/8,000 together with
mandatory metadata validation. The generator now consumes the official hosts
variants and rejects missing or duplicate required metadata, incorrect title
or variant, malformed or duplicate domains, non-null hosts targets, mismatched
declared output counts, source subdomain or DNS volumes below one million,
generation or oldest-record timestamps older than 14 days or over 24 hours
in the future, and oldest records newer than generation. These checks fail
the normal release; they do not silently omit feeds. Existing total counts,
public-suffix rejection, IP poison guards and size limits remain in force.

The source files and format are documented upstream:

- [First-party hosts](https://hostfiles.frogeye.fr/firstparty-trackers-hosts.txt)
- [Multiparty hosts](https://hostfiles.frogeye.fr/multiparty-trackers-hosts.txt)
- [Export script](https://git.frogeye.fr/geoffrey/eulaurarien/src/branch/master/export_lists.sh)
- [Pruning script](https://git.frogeye.fr/geoffrey/eulaurarien/src/branch/master/prune.sh)

The upstream pipeline prunes old records before exporting. That mechanism is
consistent with variable list volume; it does not prove the cause of this
particular reduction. Future unexpected reductions require investigation.

# Lossless fingerprint packing

Growth in the other feeds brought the live aggregate to 183,430 unique host
fingerprints, requiring 1,100,612 bytes with the previous six bytes per record.
That exceeded the existing one MiB embedded-data limit. The current format
stores the leading fingerprint byte as a bucket number: 257 four-byte offsets
delimit the 256 buckets, and each record stores its remaining five bytes.
This retains every fingerprint bit, all feeds and the original size limit.
For that aggregate it uses 918,210 embedded bytes including the pepper.
Lookup searches only within the selected bucket and allocates no heap memory
on the ASCII path.

# Network updates

The owner decided on 2026-11-28 that the blocker's lists update from the
network as signed files (connect issue 80, "update new lists from the
network"). A block-list release publishes a newly generated list, signed.
The owner runs that release by hand; it is not part of the nightly. Apps with
the blocker on check about once a day, verify the file against a key built
into connect, and swap it in. The built-in list stays the fallback.

## The file

`ip_blocker_update.go` defines format v1:

- the magic `URBLKUP1`;
- the version, which is the generation time in unix seconds;
- the 32-byte pepper;
- the three record counts;
- the packed tables, byte for byte as in `ip_blocker_block.go`;
- an Ed25519 signature over every byte before it.

The generator writes both outputs from one data set: `ip_blocker_block.go`
and, with `-update-out`, the unsigned payload. For the same inputs, pepper
and version (`-pepper-hex`, `-version-unix`), both outputs are byte for byte
the same. The generated file sets `blockerEmbeddedVersion` from its `init`.
A data file from before versions leaves it at 0, which orders below every
update.

## Publishing

The owner decided on 2026-11-29 that a signed list ships as a release of its
own. The owner runs it by hand, and the signing key stays in the private
release repository. The nightly still regenerates the embedded lists
(`ip_blocker_block.go`) for each build, but it does not sign or publish an
update.

The block-list release does these steps:

1. It runs this generator, with its feed validation, in a fresh worktree of
   connect's `origin/main`, and writes the payload with `-update-out`.
2. It signs the payload and uploads it as
   `https://apt.ur.io/blocker/v1/urnetwork-blocker-update.bin`, with a copy
   per version beside it.
3. It downloads both back and verifies them against the compiled key.

apt reads only its own paths on that host, and no updater reads `blocker/`.

Apps never fetch from that host. The api serves the file at
`GET /blocker/update`. Each api process downloads the published copy on a
timer and keeps the newest copy that verifies under the compiled key. It
serves that copy with a `304` for a caller that already holds that version
or a newer one.

The channel is the api because apps already reach it through the same
transport as every api call. That transport includes the fallbacks that keep
it reachable in censored networks: DoH, extenders and the other client
strategy routes. An extender forwards only to the platform's own hosts, so a
storage URL would get none of those routes. A storage or CDN host can also be
blocked or throttled in some of the countries that need the lists, and
fetching from it would show each user's address to a third party. The
storage host is only the api's origin.

## Failures

The release fails with the reason and publishes nothing in these cases:

- a feed fails validation;
- the generator writes no payload;
- the payload does not decode;
- the signing key is not the compiled one;
- the version is not newer than the published one.

Apps keep the list they have.

## The client

The logic is in connect (`BlockerUpdater`), and the sdk wires it into each
app device (`DeviceLocal`). The app UI does not change.

- The updater follows the blocker's own enabled state. While the blocker is
  off it fetches and reads nothing, and the blocker holds only its built-in
  list. Each flavor keeps its current blocker behaviour.
- While the blocker is on, it checks about once a day: every 24 h plus up to
  4 h of jitter. The next check time is kept in the app's storage directory,
  so a restart adds no check. A device with no check scheduled checks within
  15 minutes. A failed check retries after 1 h, doubling to a day.
- It fetches through the device's api transport with no credential.
- It refuses a file over 2 MiB. It verifies the signature against the
  compiled key and refuses any version not newer than the one it holds or
  embeds, so there is no rollback. It also refuses a version more than 48 h
  past the device clock.
- It writes the verified file to the storage directory (`blocker_update.bin`)
  through a temporary file and a rename. Only then does it swap the data set
  in, atomically for every lookup.
- On any error it keeps the current data set. A `404` (nothing published) or
  a `304` (nothing newer) is a quiet, completed check.
- At the next enable it applies the cached file if that verifies and is
  newer than the built-in list. A cached file that does not verify, is over
  the size cap, or is older than the built-in list is removed, and the
  built-in list stays.
- Hosted devices, which embed many devices in one process, get no updater.
  They keep the built-in list of their release.

## Signing key

The production key was made on 2026-11-29. Its public half is
`blockerUpdatePublicKeyHex` in `ip_blocker_update.go`, and apps and the api
verify every file against it.

The private half is kept encrypted in the private release repository. Only
the block-list release reads it. It is never printed, and it never goes in
the vault, which ships to services.

With no key compiled in, `DefaultBlockerUpdateSettings` trusts nothing and
`NewBlockerUpdater` returns nil. No app fetches or reads anything, and the
api route answers `404`. Tests use keys made from fixed test seeds or in
temporary directories.

`go run ./blocker/sign -generate-key <file>` makes such a key pair. It writes
the private key with mode 600, never replaces an existing key, and prints
only the public key line. `openssl genpkey -algorithm ed25519` from OpenSSL 3
makes the same PKCS#8 key; the macOS system `openssl` is LibreSSL, which
cannot. `go run ./blocker/sign -public-key -key <file>` prints the public key
line of a key. `go run ./blocker/sign -key <file> -in <payload> -out <signed>`
signs a payload by hand, and refuses any key but the compiled one.

## Privacy

Every device downloads the same whole file. A check names no host and no
account, so the server learns nothing about what a device looks up. Lookups
stay on the device, against the local tables.
