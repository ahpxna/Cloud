# Private Family Access with Tailscale (no domain, no Apple fee)

For parents using iPhones, see [Hướng dẫn cho ba mẹ](../huong-dan-gia-dinh.md).

This path replaces the domain, Cloudflare Tunnel and the App Store/TestFlight
app with three free pieces:

1. **Tailscale** puts the server and each family phone on one private network
   and gives the server an HTTPS name such as
   `https://family-photos.<tailnet>.ts.net`. Nothing is exposed to the public
   Internet.
2. The **web app** at `/app/` works like the iPhone Photos app: timeline by
   date taken, albums and folders, albums shared with the family (likes,
   comments, contributions), favourites, hidden items, a 30-day Recently
   Deleted, places, Live Photos, cutting part of a video, saving to the Photos
   app, ZIP downloads, and upload progress with ✕ to stop a stuck upload.
3. An **iOS Shortcut** appears in the Photos share sheet (and on the Home
   Screen with a menu) and uploads originals with an upload-only key.

## One-time server setup

1. Create a free Tailscale account. In the admin console:
   - **DNS** → enable **MagicDNS** and **HTTPS Certificates**.
   - **Settings → Keys** → generate an auth key (one-time use is fine).
2. Put the key in `.env` as `TAILSCALE_AUTHKEY=` (optionally change
   `TAILSCALE_HOSTNAME`), then:

   ```bash
   make tailnet-up
   ```

   It prints the web app address and records it as `CANONICAL_HOST`, so
   `http://…` and the short name `http://family-photos/` redirect to it over
   HTTPS (the certificate covers only the full name). The key is only needed for this first start;
   the node identity is kept in `.data/tailscale` (back it up with the host, do
   not commit it). You may clear `TAILSCALE_AUTHKEY` afterwards.
3. In the admin console **Machines** list, open the server → **Disable key
   expiry**, otherwise the server drops off the tailnet after 180 days.
4. Create each family account on the server: `make create-user EMAIL=…`.

## On each family iPhone (once)

1. Create a [one-time join key](#join-keys-for-family-phones) for the phone.
2. In the admin panel: **Người dùng → Thêm người**, paste the key, **Gửi link cài
   đặt**. Someone who already has an account gets the link from **Cài đặt → Mời
   người nhà**. A Tailscale invite link (**Users → Invite**) works in the same
   field for people who want their own Tailscale account.
3. They open it in Safari and tap one button per screen: Tailscale from the App
   Store, then the join key, which the page has already copied. Once the phone reaches the server the page opens
   the web app by itself; after sign-in it adds the **Family Cloud** shortcut and
   checks that it works.
4. Tailscale → profile picture → **VPN On Demand** → set Wi-Fi and Cellular to
   **Always**, so the phone reconnects after restarts and updates.
5. Test: Photos → select a photo → Share → **Family Cloud** (choose **Luôn cho
   phép** the first time), then open **Tải lên** and wait for **Đã sao lưu ✓**.

iOS does not let a page switch on a VPN, sign in to Tailscale or add a shortcut
without the person's own tap, so those taps stay.

### Join keys for family phones

A key is used once, for one phone. A tag keeps the phone signed in: without one
Tailscale signs it out after 180 days and counts it as your own device.

Once, in the Tailscale console → **Access controls**, add to the policy:

```json
"tagOwners": { "tag:family": ["autogroup:admin"] }
```

For each phone: **Settings → Keys → Generate auth key**, leave **Reusable** and
**Ephemeral** off, set a short expiry, turn on **Tags** and choose `tag:family`.
Treat the message that carries the key like a password: until it is used, anyone
who has it can join the tailnet. The default policy lets every device reach every
other one; limit `tag:family` to the server's port 443 if your other machines
are in the same tailnet.

The first page is `web/setup`, published by `.github/workflows/setup-page.yml`
because a phone outside the tailnet cannot reach the server. The server address
and the key are in the part of the link after `#`, which is never sent to the
site.

### Changing the shortcut

`scripts/build-shortcut.py family-cloud.shortcut` builds and signs it (macOS
only). Open the file, add it, then right-click it in
Shortcuts → **Share → Copy iCloud Link** and put that link in `SHORTCUT.link` in
`internal/webapp/static/setup.js`. The shortcut
itself holds no key: **Kết nối** hands it the address and an upload key, which it
keeps in `family-cloud.txt` under **Files → On My iPhone**.

## Two-step sign-in (optional, recommended for the operator)

In the web app: **Cài đặt → Xác thực 2 bước → Bắt đầu bật**, enter the current
password, then on the same iPhone tap **Thêm vào app Mật khẩu** (no QR scan
needed; the QR is for enrolling from a computer), enter the 6-digit code, and
save the recovery codes. Every device is then signed out; sign in again and
Safari fills the code from the Passwords app. Tailnet-only access already keeps
strangers out, so MFA is optional for parents.

## Sharing between family members

Every person gets their own account (`make create-user EMAIL=…`) and sets a
display name in **Cài đặt → Tên của bạn**. Libraries stay private. To share,
create an album in **Chia sẻ → ＋** (or **⋯ → Chia sẻ với người trong nhà** on an
existing album) and tick people. Members see the album, like and comment, and
add their own photos unless the owner turned that off. Removing someone (or
them leaving) takes back their access and the photos they added. New activity
shows as a dot on the **Chia sẻ** tab.

## Recently Deleted and hidden items

Deleting moves items to **Album → Đã xoá gần đây**, where they stay 30 days
(the gateway purges older ones hourly) and can be restored. Sending the same
photo again also restores it. **Đã ẩn** keeps items out of the library and every
album. Permanent deletion removes the original from the media volume; older
restic snapshots still contain it until they are pruned.

To require a password before opening either album, use **Cài đặt → Khoá album
riêng tư** and enable **Khoá album Đã ẩn và Đã xoá gần đây**. This is off by default,
including for existing accounts. Locked albums show a lock instead of a count.
Tap **Mở khoá album** and enter the account password; on iPhone, a saved password
can be filled through Passwords using Face ID. This uses the phone's password
manager, with no biometric information sent to the server. Incorrect passwords
count toward the same lockout as sign-in. Turning the setting off also asks for
the password.

An unlock lasts at most ten minutes on that signed-in device. Leaving the album,
backgrounding or reloading the page locks it again. Sign-out, password change
and revoking the device session also end access. When offline, the page clears
protected media immediately; server revocation requires connectivity, otherwise
the ten-minute deadline still applies. Files already downloaded or shared cannot
be taken back. Hiding/deleting a visible photo, retention cleanup, duplicate
uploads and restoring a binned photo by uploading it again continue to work.

After upgrading, apply migration **0013** and rerun database-role **finalize** so
the gateway receives the new column grants. Verify with synthetic photos: enable
the setting, open both albums and cancel the password sheet, try a wrong password,
then unlock with a saved password on iPhone. Check originals, thumbnails, video
clips and ZIP downloads; leave the album and return, background the page and
return, and wait ten minutes. Each must ask again. A second device remains locked.
Use the browser network panel to confirm `403 library_locked` for protected
requests while locked, including old ticket URLs, and that summary counts are
absent. Confirm disabling asks for the password and restores normal behavior.

## What is and is not an original

- The server never resizes, transcodes or recompresses anything. Every upload
  is verified against the SHA-256 the phone computed, and downloads return the
  same bytes. Cutting a video copies the original's frames without re-encoding.
- What iOS hands to the uploader is outside the server's control. Checked on
  an iPhone 14 Pro (iOS 26.5): the **Shortcut from the share sheet** sends a
  converted **JPEG** (not the HEIC), only the **still** of a Live Photo, and
  **without GPS**; videos arrive as an exported copy (same capture time, other
  bytes, location kept). The **web page file picker** may convert photos and
  **compresses videos**.
- For true originals (HEIC, Live Photo video, location): on a Mac, select the
  photos in Photos → **File → Export → Export Unmodified Originals**, then
  upload the folder in **Tải lên → Tải cả thư mục** (or drag it in). The server
  pairs each Live Photo's still and video by Apple's content identifier.

## Live Photos

A still and its motion video show as one item with **◎ LIVE**: press and hold
the photo (or tap LIVE) to play it. They are paired by the content identifier
both files carry, or for older uploads by base name (`IMG_1234.HEIC` +
`IMG_1234.MOV`) within 10 minutes. The share sheet sends only the still, so a
Live Photo needs the export above to keep its motion.

## Slow videos over Tailscale

`tailscale ping <phone>` from the server shows whether traffic is direct or
relayed (`via DERP(nyc)`). A relay works everywhere but is slow. On Docker
Desktop (macOS) the container sits behind two NATs and usually stays relayed.
On the always-on Linux host, prefer a direct path: run the `tailscale`
service with `network_mode: host` (or publish `41641/udp` and start
tailscaled with `--port=41641`), and allow UDP 41641 through the router. When
the phone is on the same Wi-Fi as the server, a direct LAN path is normal.
For this repo's Linux override and setup, follow [ThinkCentre setup](thinkcentre-host.md) and [compose.linux-host.yaml](../../compose.linux-host.yaml).

## Time zone

Photos store their capture time with an offset (iPhone does), and the web app
shows them in the viewer's time zone. Files without an offset are read in
`PHOTO_TIMEZONE` (an IANA name such as `Asia/Ho_Chi_Minh`; set it in `.env`
when the server's zone differs from the family's).

## Operations

- Lost phone: `make revoke-sessions EMAIL=…` (signs out the web app and revokes
  that person's Shortcut keys), or revoke one key in **Cài đặt**.
- Remove a phone from the tailnet in the Tailscale admin console.
- Upload keys can only upload. A stolen key cannot read anyone's photos.
