#!/usr/bin/env bash
#
# Build the custom Envoy image (see Dockerfile in this directory) on a
# temporary arm64 Compute Engine VM. The image is NOT pushed; it stays on
# the VM until you push it yourself or delete the VM.
#
# Usage: ./build-on-gce.sh [command]
#
#   all      (default) up + copy + build + logs + verify
#   up       create the VM and install Docker
#   copy     copy the Dockerfile to the VM
#   build    start the build in the background on the VM
#   logs     follow the build log until the build finishes
#   verify   run `envoy --version` in the built image
#   push     push the built image, using your own gcloud credentials
#   status   show VM state and whether the build is running/done
#   ssh      open a shell on the VM
#   down     delete the VM (and its disk)
#
# Settings (override with environment variables):
#   PROJECT  ZONE  VM_NAME  MACHINE_TYPE  DISK_SIZE  IMAGE_FAMILY  MAX_RUN
#
# The VM deletes itself after MAX_RUN (default 8h) as a safety net against
# forgotten instances. Run `./build-on-gce.sh down` when you're done.

set -euo pipefail

PROJECT="${PROJECT:-wozz-hass}"
ZONE="${ZONE:-us-east4-b}"
VM_NAME="${VM_NAME:-envoy-builder}"
MACHINE_TYPE="${MACHINE_TYPE:-c4a-standard-16}" # arm64, 16 vCPU / 64 GB
DISK_SIZE="${DISK_SIZE:-200GB}"
IMAGE_FAMILY="${IMAGE_FAMILY:-debian-12-arm64}"
MAX_RUN="${MAX_RUN:-8h}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DOCKERFILE="${SCRIPT_DIR}/Dockerfile"
ENVOY_VERSION="$(sed -n 's/^ARG ENVOY_VERSION=//p' "${DOCKERFILE}")"
IMAGE="us-docker.pkg.dev/${PROJECT}/public/envoyproxy:v${ENVOY_VERSION}"
REMOTE_DIR="custom_envoy" # relative to the remote user's home

log() { printf '\n==> %s\n' "$*" >&2; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

gc() { gcloud --project="${PROJECT}" "$@"; }

remote() {
	gc compute ssh "${VM_NAME}" --zone="${ZONE}" --quiet --command="$1"
}

check_prereqs() {
	command -v gcloud >/dev/null || die "gcloud is not installed"
	[[ -n "${ENVOY_VERSION}" ]] || die "could not read ENVOY_VERSION from ${DOCKERFILE}"
	gcloud auth print-access-token >/dev/null 2>&1 || die "not logged in; run: gcloud auth login"

	local enabled
	enabled="$(gc services list --enabled --filter="config.name=compute.googleapis.com" \
		--format="value(config.name)")"
	if [[ -z "${enabled}" ]]; then
		log "The Compute Engine API is not enabled in project ${PROJECT}."
		read -r -p "Enable it now? [y/N] " answer
		[[ "${answer}" =~ ^[Yy]$ ]] || die "Compute Engine API is required"
		gc services enable compute.googleapis.com
	fi
}

vm_exists() {
	gc compute instances describe "${VM_NAME}" --zone="${ZONE}" --format="value(name)" >/dev/null 2>&1
}

cmd_up() {
	check_prereqs

	if vm_exists; then
		log "VM ${VM_NAME} already exists in ${ZONE}, reusing it"
		local status
		status="$(gc compute instances describe "${VM_NAME}" --zone="${ZONE}" --format="value(status)")"
		if [[ "${status}" != "RUNNING" ]]; then
			log "Starting VM (was ${status})"
			gc compute instances start "${VM_NAME}" --zone="${ZONE}"
		fi
	else
		gc compute machine-types describe "${MACHINE_TYPE}" --zone="${ZONE}" >/dev/null 2>&1 ||
			die "machine type ${MACHINE_TYPE} is not available in ${ZONE}; set ZONE= or MACHINE_TYPE="

		log "Creating VM ${VM_NAME} (${MACHINE_TYPE}, ${DISK_SIZE} disk) in ${ZONE}; auto-deletes after ${MAX_RUN}"
		gc compute instances create "${VM_NAME}" \
			--zone="${ZONE}" \
			--machine-type="${MACHINE_TYPE}" \
			--image-project=debian-cloud \
			--image-family="${IMAGE_FAMILY}" \
			--boot-disk-size="${DISK_SIZE}" \
			--boot-disk-type=hyperdisk-balanced \
			--max-run-duration="${MAX_RUN}" \
			--instance-termination-action=DELETE \
			--labels=purpose=envoy-build
	fi

	log "Waiting for SSH"
	local i
	for i in $(seq 1 30); do
		if remote true >/dev/null 2>&1; then break; fi
		[[ "${i}" -eq 30 ]] && die "VM did not become reachable over SSH"
		sleep 10
	done

	log "Installing Docker (skipped if already installed)"
	# shellcheck disable=SC2016 # expands on the VM, not locally
	remote '
		set -euo pipefail
		if command -v docker >/dev/null; then echo "docker already installed"; exit 0; fi
		sudo apt-get update -q
		sudo apt-get install -y -q ca-certificates curl
		sudo install -m 0755 -d /etc/apt/keyrings
		sudo curl -fsSL https://download.docker.com/linux/debian/gpg -o /etc/apt/keyrings/docker.asc
		. /etc/os-release
		echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/debian ${VERSION_CODENAME} stable" |
			sudo tee /etc/apt/sources.list.d/docker.list >/dev/null
		sudo apt-get update -q
		sudo apt-get install -y -q docker-ce docker-ce-cli containerd.io docker-buildx-plugin
		sudo docker version --format "docker {{.Server.Version}} on {{.Server.Arch}}"
	'
}

cmd_copy() {
	log "Copying Dockerfile (Envoy ${ENVOY_VERSION}) to the VM"
	remote "mkdir -p ~/${REMOTE_DIR}"
	gc compute scp "${DOCKERFILE}" "${VM_NAME}:~/${REMOTE_DIR}/Dockerfile" --zone="${ZONE}" --quiet
}

cmd_build() {
	log "Starting build of ${IMAGE} on the VM (runs in the background; survives disconnects)"
	remote "
		set -euo pipefail
		cd ~/${REMOTE_DIR}
		if [ -f build.pid ] && kill -0 \$(cat build.pid) 2>/dev/null; then
			echo 'a build is already running; use: $0 logs'
			exit 1
		fi
		rm -f build.exit build.log
		nohup bash -c 'DOCKER_BUILDKIT=1 sudo docker build --progress=plain --platform linux/arm64 -t ${IMAGE} . > build.log 2>&1; echo \$? > build.exit' >/dev/null 2>&1 &
		echo \$! > build.pid
		echo started
	"
}

cmd_logs() {
	log "Following build log (Ctrl-C stops following; the build keeps running)"
	local rc=0
	remote "
		cd ~/${REMOTE_DIR}
		tail -n +1 -F build.log 2>/dev/null &
		tail_pid=\$!
		while [ ! -f build.exit ]; do sleep 15; done
		sleep 2; kill \$tail_pid 2>/dev/null
		exit \$(cat build.exit)
	" || rc=$?
	if [[ "${rc}" -eq 0 ]]; then
		log "Build succeeded: ${IMAGE}"
	else
		die "build failed (exit ${rc}); see build.log on the VM: $0 ssh"
	fi
}

cmd_verify() {
	log "Verifying the built image"
	remote "
		set -euo pipefail
		sudo docker run --rm --entrypoint /usr/local/bin/envoy ${IMAGE} --version
		sudo docker image ls ${IMAGE} --format 'image size: {{.Size}}'
	"
	cat >&2 <<EOF

Image is on the VM only (not pushed). To push it once you're happy:
  $0 push

When done, delete the VM: $0 down
EOF
}

# The VM's default service account only has read-only storage access, so
# push with a short-lived access token from your own gcloud login instead.
# The token is passed over SSH stdin and Docker is logged out afterwards.
cmd_push() {
	local registry="${IMAGE%%/*}"
	log "Pushing ${IMAGE}"
	gcloud auth print-access-token | remote "
		set -euo pipefail
		trap 'sudo docker logout ${registry} >/dev/null' EXIT
		sudo docker login -u oauth2accesstoken --password-stdin https://${registry}
		sudo docker push ${IMAGE}
	"
	log "Pushed ${IMAGE}"
}

cmd_status() {
	gc compute instances describe "${VM_NAME}" --zone="${ZONE}" \
		--format="table(name,status,machineType.basename(),scheduling.terminationTime)" ||
		die "VM ${VM_NAME} not found in ${ZONE}"
	remote "
		cd ~/${REMOTE_DIR} 2>/dev/null || { echo 'no build started'; exit 0; }
		if [ -f build.exit ]; then echo \"build finished, exit code \$(cat build.exit)\";
		elif [ -f build.pid ] && kill -0 \$(cat build.pid) 2>/dev/null; then echo 'build running'; tail -n 3 build.log;
		else echo 'no build running'; fi
	"
}

cmd_ssh() { gc compute ssh "${VM_NAME}" --zone="${ZONE}"; }

cmd_down() {
	log "Deleting VM ${VM_NAME} and its disk"
	gc compute instances delete "${VM_NAME}" --zone="${ZONE}" --quiet
}

case "${1:-all}" in
all) cmd_up && cmd_copy && cmd_build && cmd_logs && cmd_verify ;;
up) cmd_up ;;
copy) cmd_copy ;;
build) cmd_build ;;
logs) cmd_logs ;;
verify) cmd_verify ;;
push) cmd_push ;;
status) cmd_status ;;
ssh) cmd_ssh ;;
down) cmd_down ;;
*) sed -n '3,25p' "$0"; exit 1 ;;
esac
