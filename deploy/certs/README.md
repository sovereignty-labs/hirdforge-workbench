# Extra CA certificates

Any `*.crt` file (PEM) in this directory is added to the image's system trust
store at build time. Use it for a private forge, registry, or inference
endpoint signed by a CA that is not in the Debian store.

The directory ships empty. A CA that should not be baked into the image can
instead be mounted at `/tls/ca.crt`; the entrypoint appends it to the trust
bundle at start.
