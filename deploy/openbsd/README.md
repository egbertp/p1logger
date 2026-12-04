# Running p1logger on OpenBSD

Commands are run as root (or with `doas`). Paths:

| Path | Owner | Mode | |
|---|---|---|---|
| `/usr/local/bin/p1logger` | root:bin | 0555 | binary |
| `/etc/rc.d/p1logger` | root:wheel | 0555 | rc.d script |
| `/etc/p1logger/` | root:_p1logger | 0750 | config directory |
| `/etc/p1logger/p1logger.conf` | root:_p1logger | 0640 | settings |
| `/etc/p1logger/token` | root:_p1logger | 0640 | API token |

The service user can read its config but not change it, and other users can't
see the token.

## 1. Service user and group

Daemon accounts on OpenBSD start with `_`, have no login shell, have home
`/var/empty`, and use the `daemon` login class. Pick a free id below 1000. Ids
500–999 are used by packages, so check the one you choose is free:

```sh
grep -E '^[^:]*:[^:]*:870:' /etc/passwd /etc/group || echo "870 is free"

groupadd -g 870 _p1logger
useradd -u 870 -g _p1logger -c "HomeWizard P1 logger" \
        -d /var/empty -s /sbin/nologin -L daemon _p1logger

# The password field must be "*" (no password login possible):
grep '^_p1logger:' /etc/master.passwd
```

## 2. Binary, config and rc.d script

From the release archive `p1logger_vX.Y.Z_openbsd_amd64.tar.gz` (use `arm64`
for a Raspberry Pi 4):

```sh
install -o root -g bin   -m 0555 p1logger /usr/local/bin/p1logger
install -o root -g wheel -m 0555 deploy/openbsd/p1logger /etc/rc.d/p1logger

install -d -o root -g _p1logger -m 0750 /etc/p1logger
install -o root -g _p1logger -m 0640 deploy/p1logger.conf.example /etc/p1logger/p1logger.conf
install -o root -g _p1logger -m 0640 /dev/null /etc/p1logger/token
```

Edit `/etc/p1logger/p1logger.conf`: at least `P1_HOST` and `P1_SERIAL`.

## 3. Token

Run this, then press the button on the P1 Meter within two minutes. Writing
into the existing file keeps its 0640 mode:

```sh
p1logger pair -config /etc/p1logger/p1logger.conf > /etc/p1logger/token
```

## 4. Check as the service user

```sh
su -s /bin/sh _p1logger -c '/usr/local/bin/p1logger -config /etc/p1logger/p1logger.conf -check'
```

## 5. Start at boot

```sh
rcctl enable p1logger
rcctl order victoriametrics p1logger   # use your VictoriaMetrics rc.d script name
rcctl order vmetrics p1logger   # use your VictoriaMetrics rc.d script name
rcctl start p1logger
rcctl check p1logger
```

`rcctl` writes `/etc/rc.conf.local` for you. It ends up containing:

```sh
pkg_scripts=victoriametrics p1logger
```

`pkg_scripts` start in that order at the end of boot, after the network is
up. If the meter or VictoriaMetrics isn't reachable yet, p1logger keeps
retrying: it reconnects to the meter and buffers samples for VictoriaMetrics.
The flags come from the rc.d script (`-config /etc/p1logger/p1logger.conf`),
so you don't need a `p1logger_flags=` line. If you add one, it replaces the
`-config` flag, so include it:

```sh
p1logger_flags=-config /etc/p1logger/p1logger.conf -verbose
```

## 6. Logs (optional: own log file)

By default output goes to `/var/log/daemon`. To give p1logger its own file,
add to `/etc/syslog.conf`:

```
!p1logger
*.*						/var/log/p1logger
!*
```

and to `/etc/newsyslog.conf`:

```
/var/log/p1logger	root:wheel	640	7	1000	*	Z
```

```sh
install -o root -g wheel -m 0640 /dev/null /var/log/p1logger
rcctl restart syslogd
```

## pledge(2) and unveil(2)

After reading its config, token and CA, p1logger calls:

- `unveil("/etc/resolv.conf", "r")`, `unveil("/etc/hosts", "r")`, then locks
  unveil. Every other path is invisible.
- `pledge("stdio inet dns")`: network I/O only. No `exec`, no `proc`, no file
  writes.

The log shows `sandboxed: ...` at start-up. A violation kills the process with
SIGABRT, and the kernel logs it in `/var/log/messages`, e.g.
`p1logger[1234]: pledge "rpath", syscall 5`. To confirm a crash comes from
the sandbox, set `P1_SANDBOX=false` temporarily. Please report it if so.

## pf (optional)

pf can match on the socket owner, so you can limit this account to the one
outgoing connection it needs. Traffic to VictoriaMetrics on 127.0.0.1 isn't
filtered, because the default `set skip on lo` excludes loopback:

```
p1_meter = "192.168.1.50"
pass out quick proto tcp from self to $p1_meter port 443 user _p1logger
block out log quick user _p1logger
```
