# Legacy US Test PostgreSQL to RDS tooling

This directory receives the historical migration implementation from `readai-team/aibrary-devops` commit `fcfeb658572ee67853c57a9b8cffe112c00d08f3`, formerly `deployments/test/open-newapi/migrations/`. Both `migrate.sh` and `MIGRATION.md` are preserved byte for byte.

The application repository now owns this implementation. The runbook records the original US Test operation and its old host checkout paths. The US Test host has been stopped. Any future use requires a separately reviewed environment and data migration procedure.

For source inspection, read [MIGRATION.md](MIGRATION.md). The executable is [migrate.sh](migrate.sh) in this directory. Historical commands referring to `deployments/test/open-newapi/migrations/migrate.sh` locate this same script here. References to the former Compose configuration and `.env` describe historical environment inputs, which must be independently located and verified before any authorized operation.

China Test and Production migrations continue through the registered fixed migration executors and versioned application SQL. Importing this legacy tool grants no execution authority.
