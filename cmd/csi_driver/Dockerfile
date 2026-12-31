# Copyright 2025 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     https://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

FROM --platform=$BUILDPLATFORM google-go.pkg.dev/golang:1.27.4@sha256:9ca562ec61672333bbf60fdccc6af039ff9aae1eeffecfc5402954674daadc5e AS driverbuilder

ARG STAGINGVERSION
ARG TARGETARCH

WORKDIR /go/src/github.com/GoogleCloudPlatform/lustre-csi-driver
ADD . .
RUN make all GOARCH=${TARGETARCH} BINDIR=/bin

# Do not backport major Debian upgrades (e.g., bookworm -> trixie) to all GKE release branches at once without soak and backport approval, even for CVE fixes.
FROM gke.gcr.io/debian-base:trixie-v1.0.0-gke.2 AS debian
ENV DEBIAN_FRONTEND=noninteractive
ARG TARGETPLATFORM

# Install necessary dependencies and tools.
RUN clean-install bash

RUN apt-get update && apt-get install -y --no-install-recommends \
    apt \
    dpkg \
    e2fsprogs \
    mdadm \
    util-linux \
    libyaml-0-2 \
    libnl-3-200 \
    libnl-genl-3-200 \
    libkeyutils1 \
    libreadline8 \
    krb5-locales \
    libgssapi-krb5-2 \
    libk5crypto3 \
    libkrb5-3 \
    libkrb5support0 \
    libssl3 \
    libjson-c5 \
    ca-certificates && \
    rm -rf /var/lib/apt/lists/*


COPY /bin/lustre/$TARGETPLATFORM/lustre-client.deb /lustre/lustre-client.deb

# Install Lustre client utilities.
RUN dpkg -i /lustre/lustre-client.deb || apt-get -f install -y

# Verify installation
RUN dpkg-query -l | grep lustre || (echo "ERROR: Lustre client not installed!" && exit 1)

# Clean up temporary files.
RUN rm -rf /lustre

FROM debian
ARG DRIVER_BINARY=lustre-csi-driver
COPY --from=driverbuilder /bin/${DRIVER_BINARY} /${DRIVER_BINARY}
COPY --from=driverbuilder /bin/lustre-host-proxy /usr/bin/lustre-host-proxy
ENTRYPOINT ["/lustre-csi-driver"]
