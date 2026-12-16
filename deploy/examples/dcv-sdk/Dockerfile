# An image that holds your copy of the AWS DCV Web Client SDK, for the view page
# (chart value viewer.frontend.dcvSdk.image; an initContainer copies /dcvjs-esm into the page's
# web root). The SDK is not part of this repository: it is distributed under its own licence.
#
#   1. Download the Web Client SDK archive from https://download.nice-dcv.com/webclientsdk.html
#      (downloading it accepts the End User License Agreement linked there) and check it against
#      the published SHA256 checksum and signature.
#   2. Unpack it and build from the directory that contains `dcvjs-esm/`:
#        unzip nice-dcv-web-client-sdk-<version>.zip
#        docker buildx build --platform linux/arm64,linux/amd64 \
#          -f deploy/examples/dcv-sdk/Dockerfile \
#          -t <your private registry>/dcv-sdk:<version> --push nice-dcv-web-client-sdk/
#   3. Keep the image in a private registry of your own: the licence is yours, not a
#      redistribution right.
#
# The image needs `sh` and `cp` and nothing else.
FROM public.ecr.aws/docker/library/busybox:stable
COPY dcvjs-esm/ /dcvjs-esm/
USER 65532:65532
