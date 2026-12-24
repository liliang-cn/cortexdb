# Security

## Reporting a vulnerability

Report it privately through GitHub: **Security → Report a vulnerability** on
<https://github.com/liliang-cn/cortexdb/security/advisories/new>. Please do not
open a public issue.

Say which version you used, how the server or library was configured, and the
steps that show the problem.

## Supported versions

Fixes go into the latest release. There are no backports to older ones.

## Running the server

`cortexdb-grpc` serves everything in the brain. Give it a token or a key file
before it listens past this machine, and use TLS or a private network, since
the token is sent with every call. See the
[shared brain](docs/GUIDE.md#shared-brain--one-cortexdb-many-agents-and-machines)
section of the guide.
