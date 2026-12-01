# The firewall holder's image: Alpine pinned by digest, with iptables. The
# project builds and publishes it (.github/workflows/holder.yml) and burner
# runs it by its digest (HolderRef); a burner built without one builds it
# here from this same file.
FROM docker.io/library/alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN apk add --no-cache iptables
LABEL io.burner.image=holder
LABEL org.opencontainers.image.source=https://github.com/burner-ci/burner
LABEL org.opencontainers.image.description="burner's firewall holder: Alpine with iptables"
