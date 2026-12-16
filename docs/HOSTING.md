# The Myllra host in AWS

Sourceful runs its Myllra servers on one machine of their own in AWS, apart from the launcher,
which is for trying things out. Each organisation gets its own address, `NAME.myllra.io`, its own
server, its own database and its own secrets. This file says what the host is, how it was made,
and how to work with it. The commands that made it are below, so that anyone can make it again.

## What there is

All in AWS account 976075258475, region eu-north-1 (Stockholm). Every resource is named `myllra-…`
and tagged `Project=myllra`, `ManagedBy=cli`.

| Part | What it is |
|---|---|
| VPC `myllra-vpc` | 10.44.0.0/16: public subnets 10.44.0.0/24 (1a) and 10.44.1.0/24 (1b), database subnets 10.44.10.0/24 (1a) and 10.44.11.0/24 (1b) with no route out. No NAT. |
| EC2 `myllra-host` | t4g.small, Amazon Linux 2023 arm64, 30 GB gp3 encrypted, Elastic IP `myllra-host`. No key pair and no SSH: reach it with SSM. IMDSv2 with one hop, so containers cannot reach the instance's role. Security updates every night at 03:30, with no reboot. |
| RDS `myllra-rds` | PostgreSQL 17, db.t4g.micro, 20 GB gp3 (grows to 100), encrypted, private, single AZ, 14 days of backups and point-in-time restore, deletion protection. The master password is managed by RDS in Secrets Manager. |
| Security groups | `myllra-host`: 80 and 443 from anywhere. `myllra-rds`: 5432 from `myllra-host` only. |
| ECR `myllra/server` | The server image, one immutable tag per commit of `main`; the newest 50 are kept. |
| IAM role `myllra-host` | The instance's role: SSM, pull from `myllra/*`, read the secrets `myllra/*` and the RDS master secret, read the parameters `/myllra/*`, write the log groups `/myllra/*`. |
| IAM role `myllra-deploy` | For GitHub Actions on `srcfl/myllra` `main` only (OIDC): push `myllra/server` and run the SSM document `myllra-deploy` on instances tagged `Project=myllra`. Nothing else. The repository uses GitHub's immutable subject, so the trust names `repo:srcfl@101412176/myllra@1482212623:ref:refs/heads/main`. |
| SSM document `myllra-deploy` | Takes a commit SHA, fetches `deploy/myllra_host.py` at that commit and runs its `deploy`. |
| Parameters | `/myllra/host`: shared settings. `/myllra/orgs/NAME`: one organisation's address, port, order and plain settings. |
| Secrets | `myllra/NAME/env`: one organisation's admin token, encryption key, database password and any other secret setting. |
| Log groups | `/myllra/NAME` for each organisation's server, `/myllra/caddy`; 30 days. |

On the host, Caddy runs in a container on the host network. It ends TLS for every address, gets
each certificate from Let's Encrypt by itself, and passes the address to its organisation's
container on 127.0.0.1. Each organisation's server runs in its own container: read-only, with no
capabilities, 512 MB at most. Nothing on the host needs to be kept: a new machine rebuilds every
organisation from the parameters, the secrets and the image.

Cost at list price, about 35 USD a month: the instance 12.60, the RDS instance 11.70 and its
storage 2.60, the Elastic IP 3.65, the instance's disk 2.50, secrets 0.40 for each organisation,
logs a little.

## How a push gets out

The CI job `host` in [.github/workflows/ci.yml](../.github/workflows/ci.yml) runs after the checks
pass on `main`. It builds the image on an arm64 runner, pushes it to ECR with the commit's SHA as
its tag, and runs the SSM document `myllra-deploy` on the host. The host then rolls each
organisation in turn, the lowest `order` first, so the first is the canary:

1. start the new image on the organisation's other port (blue and green: `port` and `port + 1`);
2. wait for `/healthz` to answer `{"ok":true}`; if it does not, remove the new container, keep the
   old one serving, and fail the deploy;
3. point Caddy at the new port; Caddy reloads without dropping open connections. If it refuses, put
   its old settings back, remove the new container, keep the old one serving, and fail the deploy;
4. stop the old container, which answers its held waits and streams before it exits.

So a deploy never stops an organisation. The job runs only while the repository variable
`MYLLRA_AWS_DEPLOY_ROLE` holds the role's ARN.

## Work with it

[deploy/host.py](../deploy/host.py) does everything from a machine with AWS access (the `admins`
group). It reaches the host through SSM.

```bash
deploy/host.py status            # what runs, and whether each organisation is healthy
deploy/host.py add NAME          # a new organisation at NAME.myllra.io, up to a first key
deploy/host.py up NAME           # push its settings again and roll its server
deploy/host.py deploy [SHA]      # what CI does, by hand (default: origin/main)
deploy/host.py logs NAME [MIN]   # its server's log
deploy/host.py install           # put this checkout's myllra_host.py on the host
```

`add` makes the address in DNS: with `CLOUDFLARE_API_TOKEN` (DNS edit on myllra.io) if it is set,
else with Cloudflare's `cf` command line if you are signed in to it; otherwise it names the A record
to make. It never changes a record that already exists.

The organisations on the host: `demo` (demo.myllra.io, order 50), a place to try things and to
give reviewers, such as OpenAI's, an account of their own.

A plain setting of one organisation, such as `MYLLRA_GOOGLE_CLIENT_ID`, goes in the `env` object of
its parameter `/myllra/orgs/NAME`. A secret one, such as `MYLLRA_GOOGLE_CLIENT_SECRET`, goes in its
secret `myllra/NAME/env`. Then `deploy/host.py up NAME`.

A shell on the host, when you need one:

```bash
aws ssm start-session --region eu-north-1 --target "$(aws ec2 describe-instances --region eu-north-1 \
  --filters Name=tag:Role,Values=myllra-host Name=instance-state-name,Values=running \
  --query 'Reservations[0].Instances[0].InstanceId' --output text)"
```

## Back up and restore

RDS keeps 14 days of backups and can restore to any second in them: restore to a new instance
with `aws rds restore-db-instance-to-point-in-time`, then dump the one database you need from it.
Take a manual snapshot before anything risky (`aws rds create-db-snapshot`); it does not expire.
The host holds no data. If it is lost, make a new instance as below, move the Elastic IP to it,
run `deploy/host.py install` and `deploy/host.py deploy`.

## How it was made

The VPC limit in the region was 5, all in use, so it was raised to 10 first (Service Quotas, VPCs
and internet gateways per region). Then, with the AWS CLI, in this order: the ECR repository and
its lifecycle rule; the roles `myllra-host` (with its instance profile) and `myllra-deploy`, whose
trust names the repository's immutable subject on the account's existing GitHub OIDC provider;
the SSM document `myllra-deploy`; the VPC, its internet gateway, subnets, route table and security
groups; the RDS subnet group `myllra-db` and the instance `myllra-rds`; the EC2 instance
`myllra-host` with the user data that installs Docker, a 1 GB swap file and the nightly security
updates; the Elastic IP; the parameter `/myllra/host`. The policies are in the account: read them
with `aws iam get-role-policy --role-name myllra-host --policy-name myllra-host` (and the same for
`myllra-deploy`).
