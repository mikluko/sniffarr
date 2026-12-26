### Fixed

- Stopping the API while clients are connected closes its database and NATS store and exits with status 0, after 5 seconds rather than 15.
