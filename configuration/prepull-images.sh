#!/bin/bash

# Pre-pulls the images of the jobs that agents create on demand, so the first
# request does not wait for the image downloads (jobs use IfNotPresent).
# Best-effort: a failed pull only prints a warning.
# Override the images with PREPULL_IMAGES="vfl-train vfl-train-model sidecar".

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" &> /dev/null && pwd)"
source "${SCRIPT_DIR}/../dynamos.conf"

if ! command -v docker &> /dev/null; then
    echo "docker not found, skipping image pre-pull."
    exit 0
fi

images="${PREPULL_IMAGES:-vfl-train-model vfl-train sidecar}"

echo -e "\nPre-pulling job images (tag: ${DYNAMOS_IMAGE_TAG})...\n"
for image in ${images}; do
    full_image="${DOCKERHUB_ACCOUNT}/${image}:${DYNAMOS_IMAGE_TAG}"
    echo "Pulling ${full_image}"
    $SUDO docker pull "${full_image}" || echo ">!< WARNING: could not pull ${full_image}. >!<"
done

exit 0
