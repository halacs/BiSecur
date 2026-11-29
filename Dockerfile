FROM ubuntu:24.04
ARG TARGETPLATFORM
ARG VERSION

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    && rm -rf /var/lib/apt/lists/*

COPY $TARGETPLATFORM/halsecur /halsecur
RUN chmod +x /halsecur && \
    echo ${VERSION} > /version.txt

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -f http://localhost:8080/health || exit 1

ENTRYPOINT ["/halsecur"]