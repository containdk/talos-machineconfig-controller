# The agent that cuts the Kubernetes API on a control plane for the outage
# scenarios. The test builds it and pushes it to its own registry.
FROM alpine:3.22
RUN apk add --no-cache nftables
COPY block.sh /block.sh
ENTRYPOINT ["/bin/sh", "/block.sh"]
