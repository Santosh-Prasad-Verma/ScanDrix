# syntax=docker/dockerfile:1
# P0-05: Lightweight VPC SCM Egress Allowlist Proxy (Squid CONNECT :3128 -> github.com/gitlab.com/bitbucket.org :443 ONLY)
FROM alpine:3.21

RUN apk add --no-cache squid && \
    install -d -o squid -g squid /var/cache/squid /var/log/squid /var/run/squid

COPY docker/squid/squid.conf /etc/squid/squid.conf
RUN squid -k parse -f /etc/squid/squid.conf

USER squid:squid
EXPOSE 3128
ENTRYPOINT ["squid", "-N", "-d", "1", "-f", "/etc/squid/squid.conf"]

