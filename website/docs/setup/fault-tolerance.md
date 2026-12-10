# Fault tolerance

Given the millions of objects found in a typical Microsoft 365 tenant,
Corso is optimized for high-performance processing, hardened to
tolerate transient failures and, most importantly, able to restart backups.

Corso’s fault-tolerance architecture is motivated by Microsoft’s Graph
API variable performance and throttling. Corso follows Microsoft’s
recommend best practices (for example, [correctly decorating API
traffic](https://learn.microsoft.com/en-us/sharepoint/dev/general-development/how-to-avoid-getting-throttled-or-blocked-in-sharepoint-online#how-to-decorate-your-http-traffic))
and, in addition, implements a number of optimizations to improve
backup and restore reliability.

## Recovery from transient failures

Corso, at the HTTP layer, will retry requests (after a HTTP timeout,
for example) and will respect Graph API’s directives such as the
`retry-after` header to backoff when needed. This allows backups to
succeed in the face of transient or temporary failures.

## Staying within Exchange Online's limits

Microsoft applies throttling limits to protect the service for everyone.
For Exchange Online (mail, calendar, contacts) the limits are counted
[per app, per mailbox](https://learn.microsoft.com/en-us/graph/throttling-limits#outlook-service-limits):
at most 4 requests in flight at the same time, and at most 10,000
requests in 10 minutes. A request above the concurrency limit is rejected
with `429 Too Many Requests` and the message "Application is over its
MailboxConcurrency limit". A rejected request still counts against the
app's limits and has to wait the `Retry-After` time before it is sent
again, so going over the limit makes a backup slower, not faster.

Corso therefore keeps itself under the limit rather than relying on retries:

- All Graph requests one backup sends to a mailbox, whether they fetch items,
  attachments or pages of a listing, pass through **one shared limit** of 4
  concurrent requests (lower if `--fetch-parallelism` asks for less).
  Earlier versions gave item fetches and attachment fetches a limit of
  4 each, so a mail backup could have 8 requests in flight against one
  mailbox, and Exchange rejected a large share of them.
- When Graph answers `429` with a `Retry-After` header, **every request
  to that mailbox pauses** for that time, not only the one that was
  rejected, as the [throttling guidance](https://learn.microsoft.com/en-us/graph/throttling)
  asks.
- If an item is still throttled after the HTTP-level retries, Corso
  waits progressively longer (15 seconds up to 5 minutes) and tries
  that item again, instead of giving up on it. A single throttled item
  would otherwise mark the whole mailbox backup as incomplete and it
  would be discarded.

Because the limits are per mailbox, backing up several mailboxes at the
same time does not make any one mailbox busier. `corso backup create
exchange --parallel-mailboxes N` (1 to 8, default 1) backs up up to N
mailboxes at once. Each mailbox in flight gets its own Graph clients and
so its own allowance of 4 concurrent requests; the repository is shared.
Each mailbox in flight needs its own memory: in one measurement a single
large mailbox (about 70,000 items) peaked at about 1.1 GiB, so size the
memory available to Corso accordingly. Results and errors are reported per
mailbox, in the order the mailboxes were given, and one mailbox failing
does not stop the others.

## Restarting from permanent API failures

The Graph API can, for internal reasons, exhibit extended periods of
failures for particular Graph objects. In this scenario, bounded retries
will be ineffective. Unless invoked with the
fail fast option, Corso will skip over these failing objects. For
backups, it will move forward with backing up other objects belonging
to the user and, for restores, it will continue with trying to restore
any remaining objects. If a multi-user backed is in progress (via `*`
or by specifying multiple users with the `—user` argument), Corso will
also continue processing backups for the remaining users. In both
cases, Corso will exit with a non-zero exit code to reflect incomplete
backups or restores.

On subsequent backup attempts, Corso will try to
minimize the work involved. If the previous backup was successful and
Corso’s stored state tokens haven’t expired, it will use [delta
queries](https://learn.microsoft.com/en-us/graph/delta-query-overview),
wherever supported, to perform incremental backups.

If the previous backup for a user had resulted in a failure, Corso
uses a variety of fallback mechanisms to reduce the amount of data
downloaded and reduce the number of objects enumerated. For example, with
OneDrive, Corso won't redo downloads of data from Microsoft 365 or
uploads of data to the Corso repository if it had successfully backed
up that OneDrive file as a part of a previously incomplete and failed
backup. Even if the Graph API might not allow Corso to skip
downloading data, Corso can still skip another upload it to the repository.
