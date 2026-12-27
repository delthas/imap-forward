# imap-forward

A simple tool that copies/moves messages from one IMAP mailbox (folder) to another.

It supports copying the messages as a one-time operation, or continuously as a daemon.

## Install

```shell
go install github.com/delthas/imap-forward@latest
```

## Usage

imap-forward reads its configuration from `imap-forward.scfg` in the current directory, or from the file passed with `-config`:
```shell
imap-forward -config /path/to/imap-forward.scfg
```

To copy messages from inbox `foo@example.com` to `bar@other.example.com` once:
```
upstream {
    address example.com
    username foo@example.com
    password himom
}
downstream {
    address other.example.com
    username bar@other.example.com
    password hidad
}
```

Servers are connected to over TLS; `address` defaults to port 993.

The `folder` directive selects the upstream folder (default: `INBOX`) and the downstream folder (default: the upstream folder).

To continuously move/forward messages instead, add:
```
move true
sync true
```

`verbose true` prints debug logs to stdout.

## Acknowledgements

This is built on [go-imap](https://github.com/emersion/go-imap) ;)

## License

MIT
