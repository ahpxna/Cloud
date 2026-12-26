# Admin panel

The panel is part of the web app: **Cài đặt → Quản trị máy chủ**. Only accounts
with the `admin` role see it. Everyone else gets the same answer as for a page
that does not exist.

## Turn it on

```
make set-role EMAIL=name@example.com ROLE=admin
```

Reload the web app. The role is read from the database on every request, so
`ROLE=member` closes the panel at once. The last admin cannot be demoted or
disabled. The gateway uses `ADMIN_DB_PASSWORD` for account changes; without it
the panel is off.

Reading needs the sign-in only. Every change needs the account password, and
the panel asks again after 10 minutes, after a restart, or on another device.
Changes are kept in **Gỡ lỗi → Lịch sử thay đổi** (table `admin_events`).

## What it controls

| Page | Use it to |
|---|---|
| Tổng quan | See what needs attention: a missing or full drive, an old backup, failed uploads |
| Ổ đĩa | Add a connected drive, measure its speed, stop or restart new photos on it, empty and release it |
| Ổ đĩa → Chia đều | Start or stop balancing, choose percent or bytes, the threshold, the speed and night-only moves |
| Sao lưu | Choose Google Drive and a backup drive, set the schedule and retention, start, verify or cancel |
| Người dùng | Create accounts, set roles and quotas, reset passwords or MFA, sign devices out, disable |
| Cài đặt máy chủ | Pause uploads, change free-space and concurrency limits and how long deleted photos stay |
| Gỡ lỗi | Retry or remove failed uploads, check every original, rebuild previews, read logs, save a debug file, restart |

An admin can move, check, back up and restore files without seeing private
photos; root with the media key can decrypt them.
An admin password or two-factor reset shows a notice to the owner for 30 days.
Users can change their password in settings, signing out their other devices
while keeping their iPhone shortcut upload keys.

## Add a family member

**Người dùng → Thêm người** creates the account, then **Gửi link cài đặt** sends
one message with the setup link, the email and the password. The link leads
through Tailscale, sign-in, the shortcut and the Home Screen icon. For someone
whose phone is not in the tailnet yet, first put a
[one-time join key](tailnet-family.md#join-keys-for-family-phones) in the field
above the button; the phone then joins without a Tailscale account.

## Drives

New photos go to the drive that is least full, so drives of different sizes
fill evenly. When drives drift apart by more than the threshold, photos move in
the background. Each file is copied, read back and compared before the old copy
is deleted. A crash in between leaves the photo readable, and the move is
finished or undone at the next start.

To add a drive, connect it and run `sudo make add-drive` on the host, then press
**Thêm ổ này**. To take one out, press **Gỡ ổ**, wait until no photos are left,
press **Hoàn tất gỡ ổ**, run the command the panel shows, and only then unplug.

A drive that is unplugged without this keeps its photos: they show as
unavailable until it is connected again, and everything else keeps working.
Balancing is not a backup. Each photo is on one drive only.

## Google Drive

Signing in to Google happens on the host, never in the panel:

```
make connect-google-drive
```

Then turn on **Google Drive** under **Sao lưu**. Backups are encrypted. Keep the
recovery code from `make show-backup-key` away from the server; without it no
backup can be opened. See [backup and restore](backup-restore.md).

## Debug file

**Tải file gỡ lỗi** saves the version, limits, drive and backup states, the last
file check and recent logs. It has no passwords, keys or photos. Read it before
sending it to anyone.
