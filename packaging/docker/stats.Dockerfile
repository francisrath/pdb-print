# The usage report collector (cmd/pdb-print-stats, docs/telemetry.md), built by GoReleaser.
# distroless static: non-root user, no shell. Mount a writable volume at /data.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/pdb-print-stats /usr/bin/pdb-print-stats
EXPOSE 8080
ENTRYPOINT ["/usr/bin/pdb-print-stats"]
CMD ["--addr", ":8080", "--file", "/data/reports.jsonl"]
