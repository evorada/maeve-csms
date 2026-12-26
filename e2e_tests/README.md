# End-to-end tests

## Description

Runs end-to-end tests against Everest (Charge station and EV simulator) along with CSMS. This performs the following tests:
- Plug-in a connector
- Authorise a charge (using RFID or ISO-15118)
- Start a charge
- Stop a charge
- Unplug a connector


## Steps

1. Run the following bash script to start the docker containers for Everest and CSMS and execute the end-to-end tests
```shell
./run-e2e-tests.sh
```

The tests need no outside service but the Docker images: `everest/scripts/generate-local-pki.sh` makes a CA and the
certificates of the charge station and the EV on every run, and `docker-compose.maeve.yml` has the gateway trust that CA.

`TestISO15118Charge` (Plug and Charge) is skipped. It needs contract certificates of the
[Hubject test PKI](https://hubject.stoplight.io/), which `everest/scripts/setup-everest.sh -b <token>` requests.
