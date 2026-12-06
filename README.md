_Disclaimer: The author is NOT a cryptographer and this work has not been reviewed. This means that there is very likely
a fatal flaw somewhere. Cashu is still experimental and not production-ready._

_Don't be reckless:_ This project is in early development; it does, however, work with real sats! Always use amounts you
don't mind losing.

_This project is in active development; it has not gone through optimization and refactoring yet_.

# Nutmix

Cashu protocol mint focused on ease of use and feature completeness.

Please test in Mutinynet at: *https://mutinynet.nutmix.cash*

This is an alternative Cashu mint written in go. It's specifically just a mint with the objective to minimize the code
and complexity.  
## Objective
The mint includes it's proper dashboard to manage administration and logs. 

### Run the Mint

This project is thought to be able to be ran on a docker container or locally.

Here is what you need to know to change to run nutmix in docker:
*Most of the setup process will happen inside the Admin dashboard.* 

You'll need  the correct variables in an `.env` file first. Use the env.example file as reference.

- You need to make sure to use a strong `POSTGRES_PASSWORD` and make user the username and password are the same in the
`DATABASE_URL`

- Add private key using the `MINT_PRIVATE_KEY` enviroment variable or pick connect to a remote signer. 

- To login into the admin dashboard and change the rest of settings add your npub to `ADMIN_NOSTR_NPUB` enviroment variable. 

The mint will stop and Print out what you are missing if you don't have this 4 Items setup.


### Running docker 
In case you want to run the docker compose file using traefik and you also need to fill variables below `HOSTING` for your domains.
If you have this correctly setup it should be as easy as running a simple docker command on linux:

```bash 
docker compose up -d 
```

### Upgrading from schema 42 to 43: reconcile pending melts first

The legacy `melt_change_message` table did not record output order. Migration 43 refuses to guess that order for a pending melt with multiple change outputs. Pending melts with zero or one output do not need to be drained for this check.

Pause new melt submissions on every instance, but keep the old mint and its Lightning backend available for quote-status checks. From the repository root, run the [read-only legacy change preflight](internal/database/goose/legacy_change_preflight.sql) on **schema 42**:

```sh
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f internal/database/goose/legacy_change_preflight.sql
```

Handle each reported quote according to its `category`:

- **`pending_multiple_outputs`:** Request `GET /v1/melt/quote/bolt11/<quote>` on the old mint to reconcile the **original** payment. Do not submit another payment. If the outcome is unknown or still pending, wait. After settlement or definitive failure, rerun the preflight: settlement with zero change can leave blank outputs behind even though the quote is now `PAID`.
- **`nonpending_change`:** A quote state alone is not evidence that a blank is disposable. For the known `PAID`/zero-change case, match the invoice and payment to confirmed Lightning settlement, verify that the complete input set is `SPENT`, and reconstruct the amount due using the original units and keyset fees. The inputs must exactly cover the paid principal, actual routing fee (not the fee reserve), and mint input fee. Verify no change was owed or issued and no `recovery_signature` references any candidate `B_`. If evidence is incomplete, a signature exists, or the state is unexpected (including `NULL`), stop and investigate. For `UNPAID`, require evidence of definitive failure of the original attempt, released inputs, and no issued change before treating its blanks as stale.
- **`orphan_change`:** There is no quote to poll. Retain the rows. Use a trusted schema-42 backup and payment records to recover the original quote and its proof/settlement history in an isolated copy. If the association or outcome cannot be established, **delay the upgrade**. Do not invent a quote, mark it paid, or infer that no change is owed from the missing row.

**Removing verified stale blanks on schema 42:** Stop all writers, take a restorable backup, and export the exact candidate rows and reconciliation evidence. In one transaction, lock `melt_request`, `melt_change_message`, `proofs`, and `recovery_signature` against writes; recheck the evidence and delete **only** the reviewed `melt_change_message` rows, matching both the quote and exact `B_` values. Use `RETURNING` to compare the deleted rows with the export before committing; roll back on any mismatch. Do not delete proofs, signatures, or quote history. This is not a blanket cleanup for nonpending or orphan rows.

With writers stopped, rerun the preflight. An empty result clears the legacy melt-change checks, not every migration check. Migration 43 rechecks the data under lock and aborts without changing it if a blocker remains.

### Downgrading from schema 43 to 42

**Treat migration 43 as irreversible for deployment planning.** Goose supports a downgrade only while schema 42 can represent the **current** issuance data without loss. Normal operation can close that window: for example, schema 42 cannot record a mint quote’s output references, an `UNUSED` change output, or a blind message’s witness.

`recovery_signature` and `melt_change_message` are read-only snapshots taken at upgrade, not live copies. A successful downgrade rebuilds them from current issuance data. If a downgrade check or the rebuild fails, the transaction rolls back: schema 43 stays active and both archives remain read-only.

For an emergency rollback, stop writers and test the downgrade on a copy of the current database before deploying the old binary. If it is refused, keep schema 43 and use a compatible binary. Do not remove the guards, discard rows, or switch the old mint to the archives. Restoring a pre-upgrade backup is disaster recovery, not a downgrade: it omits later issuance and proof spends and does not undo Lightning payments.

## Setting up a remote signer.

Right now there are two remote signer implementations. 

- [Nutvault](https://github.com/lescuer97/nutvault)
- [cdk-signatory](https://github.com/cashubtc/cdk/tree/main/crates/cdk-signatory)

There is a new enviroment variable called `SIGNER_TYPE`. If you want to use the remote signer you need to set the
options `abstract_socket` or `network`. This will then will look for the signer to connect.  If you pick network you
will also need to set the `NETWORK_SIGNER_ADDRESS` env variable.

### Setup mTLS for signer
The mint communicates with the remote signer using mTLS.
You will need to set environment variables for signaling the routes for mTLS.

```bash
SIGNER_CLIENT_TLS_KEY=<route to file>
SIGNER_CLIENT_TLS_CERT=<route to file>
SIGNER_CA_CERT=<route to file>
```

## Video Walkthrough
#### Video on .env setup
https://github.com/user-attachments/assets/4b626a1f-4107-4ba0-be87-634424e0b565

#### Walkthrough of dashboard
https://github.com/user-attachments/assets/29943daa-9429-40c0-8df5-97ca3b044a77


## Supported NUTs
[NUTs REPO](https://github.com/cashubtc/nuts/):

- [x] [NUT-00](https://github.com/cashubtc/nuts/blob/main/00.md) - Cryptography and Models
- [x] [NUT-01](https://github.com/cashubtc/nuts/blob/main/01.md) - Mint public keys
- [x] [NUT-02](https://github.com/cashubtc/nuts/blob/main/02.md) - Keysets and fees
- [x] [NUT-03](https://github.com/cashubtc/nuts/blob/main/03.md) - Swapping tokens
- [x] [NUT-04](https://github.com/cashubtc/nuts/blob/main/04.md) - Minting tokens
- [x] [NUT-05](https://github.com/cashubtc/nuts/blob/main/05.md) - Melting tokens
- [x] [NUT-06](https://github.com/cashubtc/nuts/blob/main/06.md) - Mint info
- [x] [NUT-07](https://github.com/cashubtc/nuts/blob/main/07.md) - Token state check
- [x] [NUT-08](https://github.com/cashubtc/nuts/blob/main/08.md) - Overpaid Lightning fees
- [x] [NUT-09](https://github.com/cashubtc/nuts/blob/main/09.md) - Signature restore
- [x] [NUT-10](https://github.com/cashubtc/nuts/blob/main/10.md) - Spending conditions
- [x] [NUT-11](https://github.com/cashubtc/nuts/blob/main/11.md) - Pay-To-Pubkey (P2PK)
- [x] [NUT-12](https://github.com/cashubtc/nuts/blob/main/12.md) - DLEQ proofs
- [x] [NUT-14](https://github.com/cashubtc/nuts/blob/main/14.md) - Hashed Timelock Contracts (HTLCs)
- [x] [NUT-15](https://github.com/cashubtc/nuts/blob/main/15.md) - Partial multi-path payments (MPP)
- [x] [NUT-17](https://github.com/cashubtc/nuts/blob/main/17.md) - WebSocket subscriptions
- [x] [NUT-19](https://github.com/cashubtc/nuts/blob/main/19.md) - Cached Responses
- [x] [NUT-20](https://github.com/cashubtc/nuts/blob/main/20.md) - Signature on Mint Quote
- [x] [NUT-21](https://github.com/cashubtc/nuts/blob/main/21.md) - Clear authentication
- [x] [NUT-22](https://github.com/cashubtc/nuts/blob/main/22.md) - Blind authentication

Non official NUT:
- [x] [NUT-XX](https://github.com/cashubtc/nuts/blob/main/22.md)


## Development

If you want to develop for the project I personally run a hybrid setup. I run the mint locally and the db on docker. 

I have a special development docker compose called: `docker-compose-dev.yml`. This is for simpler development without having traefik in the middle.

The project uses just for building the project and development.

0. Install the dependencies needed to build the node packages and server.

` just install-deps `

1. run the database in docker. 

` docker compose up db -d `

2. Run the mint locally. 
    - You have to write the necessary info into enviroment variables. use the env.example
   file for ideas.

` just run-dev `

### Support 

Pull requests and suggestions are always welcomed. The more people have eyes on this the better.

If you can donate monetarily it would be greatly appreciated. The funds would go to the development of the mint and
servers for testing.


*on-chain silent payments*

```
sp1qq0fju879lh2rgvwjjd7e78pg4gnr7a8aumth8qlezdgjs2rwzk7ssq5jm7v27cuuk5dyjfurdy8t8jflkcx0sluwez350kjjd45y7nnx3vgmjqjq
```

*Donate with lightning*

[nutmix@npub.cash](https://npub.cash/pay/nutmix)


*Donate with on-chain*

```
bc1qp7lswgftpgrkt00vszrm63dmkq3nuxjv60czk6
```

*Donate with Monero*

```
84yCRZY6BXebs8xWE6Yzj6S6cE17uLhkTSynneVPmejjWAcgBtnV7UEUiZqJNLE4pXaPmXNkJuhcAYbpu49zAdVsEZqqxac
```


