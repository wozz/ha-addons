#!/bin/bash
set -ex

# generate envoy config and initial certificate secret from options
/app/main

# republish the certificate secret whenever the cert files change,
# so a long-running envoy picks up renewed certificates
/app/main watch-certs &

# Run Envoy
exec /usr/local/bin/envoy -c /data/envoy.json
