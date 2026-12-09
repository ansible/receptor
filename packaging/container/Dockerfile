FROM registry.access.redhat.com/ubi9/ubi:9.9-1796766406@sha256:737372cd5a3c4df27e642c932737787c1374241ba616b1dea5277e1a8264f252 AS builder
ARG VERSION

RUN dnf -y update && \
    dnf install -y golang make python3.12 python3.12-pip git
RUN pip3.12 install wheel

ADD source.tar.gz /source
WORKDIR /source
RUN make VERSION=${VERSION}

FROM registry.access.redhat.com/ubi9/ubi:9.9-1796766406@sha256:737372cd5a3c4df27e642c932737787c1374241ba616b1dea5277e1a8264f252
ARG VERSION

LABEL license="ASL2"
LABEL name="receptor"
LABEL vendor="ansible"
LABEL version="${VERSION}"

COPY receptorctl-${VERSION}-py3-none-any.whl /tmp
COPY receptor_python_worker-${VERSION}-py3-none-any.whl /tmp
COPY receptor.conf /etc/receptor/receptor.conf

RUN dnf -y update && \
    dnf -y install python3.12-pip && \
    dnf clean all && \
    pip3.12 install --no-cache-dir wheel && \
    pip3.12 install --no-cache-dir dumb-init && \
    pip3.12 install --no-cache-dir ansible-runner && \
    pip3.12 install --no-cache-dir /tmp/*.whl && \
    rm /tmp/*.whl

COPY --from=builder /source/receptor /usr/bin/receptor

RUN groupadd -r receptor && \
    useradd -r -g receptor -s /sbin/nologin receptor && \
    chown -R receptor:receptor /etc/receptor

ENV RECEPTORCTL_SOCKET=/tmp/receptor.sock

EXPOSE 7323

USER receptor

ENTRYPOINT ["/usr/local/bin/dumb-init", "--"]
CMD ["/usr/bin/receptor", "-c", "/etc/receptor/receptor.conf"]
