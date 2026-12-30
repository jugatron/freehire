# Run the local fork and find jobs in Vietnam

Use Docker Desktop with Linux containers or Docker Engine with Compose **2.24.4
or newer**. On Windows, open PowerShell in the folder where you want the checkout.

```sh
git clone https://github.com/jugatron/freehire.git
cd freehire
docker compose -f docker-compose.yml -f compose.local.yaml config --quiet
docker compose -f docker-compose.yml -f compose.local.yaml up -d --build
```

Open [Freehire](http://localhost:8090/jobs?countries=VN&posted_within_days=7)
after the first build finishes. The Compose overlay binds the browser interface
to loopback. If port 8090 is busy, create an untracked `.env` containing
`WEB_HOST_PORT=8091` and use that port in the links below.

- [Vietnam, posted within seven days](http://localhost:8090/jobs?countries=VN&posted_within_days=7)
- [Vietnam, remote](http://localhost:8090/jobs?countries=VN&work_mode=remote&posted_within_days=7)
- [Vietnam, Best Match](http://localhost:8090/jobs?countries=VN&sort=match&posted_within_days=7)

For Best Match, create a local account and add your own skills to the profile.
The job listings come from the public Freehire catalog, while the profile and
uploaded résumé are stored in the local Compose project. Catalog availability,
source freshness and request limits depend on the upstream service. A remote
flag alone does not establish that someone in Vietnam is eligible.

Check [health](http://localhost:8090/health) and the
[filtered search API](http://localhost:8090/api/v1/jobs/search?countries=VN&limit=1).
To diagnose startup, run
`docker compose -f docker-compose.yml -f compose.local.yaml logs --tail=80 app web`.
Use the same two files with `stop` to stop the project while retaining the local
database and uploads.

## Use Claude Code

Open Claude Code in the checkout and ask:

> Follow CLAUDE.md to start my local Freehire. Verify the health endpoint and the
> Vietnam search, then help me set up a search for my skills and preferred work mode.

This fork includes the local app changes for the online catalog, Best Match and
minimum skill match. Each user configures their own account and application workflow.
