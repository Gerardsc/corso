# Corso status page (OKD/OpenShift)

A small, dependency-free Python web page for a Corso backup run as a Kubernetes CronJob.
It answers three questions at a glance: is a backup running and how far is it, what has
been backed up per account and when, and how full is the repository storage.

It only reads: the Kubernetes API (jobs, pods, pod logs in its own namespace) with its
service account, and the repository volume mounted read-only.

## What it shows

- **Backup nu** – the running backup: step, items and bytes done against the total,
  speed over the last 1–60 minutes with the expected end time, and per account how many
  are done, which are in progress and which failed. Refreshes every 30 seconds.
  The item/byte figures come from the fork's built-in progress endpoint
  (`CORSO_WEB_ADDR`, `/voortgang.json`), reached through a Service selecting the run's pod.
- **Status** – problems: a failed run, an account without a successful backup or whose
  last one is older than `MAX_UREN`, errors in the last backup, full storage.
- **Laatste geslaagde backup per account** – from two sources, the newest wins:
  `corso backup list --json` output of a periodic overview job, and the log lines
  `completed backup` (with no failure) of the backup steps of recent runs. The second
  makes an account show up the moment its backup finishes, instead of at the next
  overview. Logs are read incrementally (`sinceTime`), and a finished step is read once.
- **Runs** and **storage** fill level.

`/status.json` gives the same data for monitoring; `/healthz` for probes.

## Configuration (environment)

| Variable      | Meaning                                         | Default         |
|---------------|-------------------------------------------------|-----------------|
| `VRIENDEN`    | comma-separated accounts to report on           | (required)      |
| `MAX_UREN`    | a last backup older than this is a problem      | `36`            |
| `VOL_PROCENT` | storage fuller than this is a problem           | `85`            |
| `TITEL`       | page title: "Corso - backup *TITEL*"            | `Microsoft 365` |
| `OPSLAG_NAAM` | how the storage is named on the page            | `repository`    |
| `PORT`        | listen port                                     | `8080`          |

It expects the namespace `corso`, a backup CronJob `corso-vrienden` whose steps are init
containers named `exchange` and `onedrive`, and an overview CronJob `corso-overzicht`
with containers `lijst-exchange` / `lijst-onedrive`; adjust the names in `app.py` for a
different layout.
