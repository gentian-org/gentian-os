# mail-policy

What Postfix asks before it takes a message from a client that signed in: how
many recipients that login has sent to in the last hour and the last day.

It speaks Postfix's policy delegation protocol
([SMTPD_POLICY_README](https://www.postfix.org/SMTPD_POLICY_README.html)) on
one TCP port and expects to be asked at the DATA stage
(`smtpd_data_restrictions = check_policy_service inet:127.0.0.1:10031`), where
Postfix knows how many recipients it accepted for the message.

| Request | Answer |
|---|---|
| No `sasl_username`, or a stage other than DATA | `dunno` |
| The message stays within both limits | `dunno`, and its recipients are counted |
| The message would pass a limit | `450 4.7.1 The sending limit of this login is reached; try again later`, and nothing is counted |

A refusal is logged with the login, its counts, its limits and the client's
address.

## Settings

| Setting | Meaning | Default |
|---|---|---|
| `-listen` | The address Postfix asks | `127.0.0.1:10031` |
| `LIMIT_HOUR` | Recipients per login in an hour; 0 is no limit | `500` |
| `LIMIT_DAY` | Recipients per login in a day; 0 is no limit | `2000` |
| `LIMITS_FILE` | A file of `login hour day` lines for logins with limits of their own; read again when it changes | none |

The counts are kept in memory, so a restart starts them at nothing.

## Build and test

The module has no dependency outside the standard library and is not part of
the repository's Go workspace:

```sh
GOWORK=off go test ./...
docker build -t mail-policy .
```

The image's tag is a hash of this directory's tracked files
(`scripts/tools/mail-policy-tag.sh`).
