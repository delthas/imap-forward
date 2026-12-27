# imap-forward

A simple tool that copies/moves messages from one IMAP mailbox (folder) to another.

It supports copying the messages as a one-time operation, or as a daemon (using IDLE for low-latency syncing).

## Usage

imap-forward reads its configuration from `imap-forward.scfg` in the current directory, or from the file passed with `-config`:
```shell
imap-forward -config /path/to/imap-forward.scfg
```

To copy messages from inbox `foo@example.com` to `bar@other.example.com` once:
```
upstream {
    address example.com:993
    username foo@example.com
    password himom
}
downstream {
    address other.example.com:993
    username bar@other.example.com
    password hidad
}
```

The `folder` directive selects the upstream folder (default: `INBOX`) and the downstream folder (default: the upstream folder).

To continuously move/forward messages instead, add:
```
move true
sync true
```

`verbose true` prints debug logs to stdout.

## Acknowledgements

This is just 200 LoC over [go-imap](https://github.com/emersion/go-imap) ;)

## License

MIT
