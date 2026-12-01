# Security policy

burner runs other people's code on your machine and holds a token with admin rights on your repositories. Please
report a security problem privately.

## Reporting

Use GitHub's private vulnerability reporting for this repository: the **Security** tab, **Report a vulnerability**.
Don't open a public issue. Say what you found, how to reproduce it, and what it lets an attacker do.

You'll get an answer within a week. A fix is released as soon as it is ready, and the advisory says who found it,
unless you'd rather it didn't.

## Supported versions

The latest release. burner is young: fixes go into the next release, not into older ones.

## What counts

Anything that breaks what [docs/security.md](docs/security.md) says burner guarantees: a job reaching what it
shouldn't, a job affecting another job or a later one, burner's token leaking, burner deleting something it didn't
make. What that page says burner doesn't protect against isn't a vulnerability, though a clearer page is welcome.
