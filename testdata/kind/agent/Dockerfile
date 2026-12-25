# The stand-in for a check image: a binary named checkd on the PATH, and a
# shell-less root, as the scanner image will have.
FROM scratch
COPY checkd /usr/bin/checkd
USER 65532:65532
