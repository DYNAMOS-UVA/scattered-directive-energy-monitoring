#!/bin/bash

# Pre-pulls the images of the jobs that agents create on demand, so the first
# request does not wait for the image downloads (jobs use IfNotPresent).
# Best-effort: a failed pull only prints a warning.
# Override the images with PREPULL_IMAGES="vfl-train vfl-train-model vfl-dp sidecar".

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" &> /dev/null && pwd)"
source "${SCRIPT_DIR}/../dynamos.conf"

if ! command -v docker &> /dev/null; then
    echo "docker not found, skipping image pre-pull."
    exit 0
fi

images="${PREPULL_IMAGES:-vfl-train-model vfl-train vfl-dp sidecar}"

echo -e "\nPre-pulling job images (tag: ${DYNAMOS_IMAGE_TAG})...\n"
for image in ${images}; do
    full_image="${DOCKERHUB_ACCOUNT}/${image}:${DYNAMOS_IMAGE_TAG}"
    if $SUDO docker image inspect "${full_image}" &> /dev/null; then
        echo ">!< WARNING: ${full_image} already exists locally, not pulling it again (it may be outdated; remove it with 'docker rmi ${full_image}' to refresh). >!<"
        continue
    fi
    echo "Pulling ${full_image}"
    $SUDO docker pull "${full_image}" || echo ">!< WARNING: could not pull ${full_image}. >!<"
done

exit 0
