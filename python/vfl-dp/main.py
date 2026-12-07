"""vfl-dp: opt-in differential-privacy stage for VFL clients.

Runs after `vfl-train` in the job chain and clips and noises the embeddings a
client returns, so only noised embeddings leave the client's pod. Everything
else (server job, other request types) is relayed unchanged. On any error the
stage returns no embeddings rather than the raw ones.
"""

import os
import sys
import threading

import numpy as np
from google.protobuf.empty_pb2 import Empty
from google.protobuf.struct_pb2 import Struct

from dynamos.ms_init import NewConfiguration
from dynamos.signal_flow import signal_continuation, signal_wait
from dynamos.logger import InitLogger
import rabbitMQ_pb2 as rabbitTypes
import microserviceCommunication_pb2 as msCommTypes
from opentelemetry.context.context import Context

import dp_mechanism

# --- DYNAMOS Interface code At the TOP ---------------------------
if os.getenv('ENV') == 'PROD':
    import config_prod as config
else:
    import config_local as config

logger = InitLogger()

stop_event = threading.Event()
stop_microservice_condition = threading.Condition()

wait_for_setup_event = threading.Event()
wait_for_setup_condition = threading.Condition()

ms_config = None

# --- END DYNAMOS Interface code At the TOP ----------------------

# Parameters arrive with every vflTrainRequest; the gateway always sends all of them.
PARAMETER_KEYS = ("dp_epsilon", "dp_delta", "dp_clip_norm", "dp_total_rounds")

rng = np.random.default_rng()
accountant = None
accountant_lock = threading.Lock()


def forward(msComm, data=None, metadata=None):
    ms_config.next_client.ms_comm.send_data(
        msComm, msComm.data if data is None else data, metadata or {})


def read_config(request):
    missing = [key for key in PARAMETER_KEYS if key not in request.data]
    if missing:
        raise dp_mechanism.DPError(f"missing parameters: {', '.join(missing)}")

    values = {key: request.data[key].number_value for key in PARAMETER_KEYS}
    rounds = values["dp_total_rounds"]
    if rounds != int(rounds):
        raise dp_mechanism.DPError(f"dp_total_rounds must be a whole number, got {rounds!r}")

    return dp_mechanism.DPConfig(
        epsilon=values["dp_epsilon"],
        delta=values["dp_delta"],
        clip_norm=values["dp_clip_norm"],
        total_rounds=int(rounds))


def privatise(msComm, request):
    """Returns (data, metadata) for the next stage; never the raw embeddings."""
    global accountant

    try:
        dp_config = read_config(request)

        if "embeddings" not in msComm.data.fields:
            raise dp_mechanism.DPError("the client returned no embeddings")

        with accountant_lock:
            if accountant is None:
                accountant = dp_mechanism.PrivacyAccountant(dp_config)
            elif accountant.config != dp_config:
                raise dp_mechanism.DPError(
                    "DP parameters changed during the job; accounting would be invalid")

            accountant.ensure_budget()
            noised = dp_mechanism.privatise_embeddings(
                msComm.data.fields["embeddings"].string_value, dp_config, rng)
            accountant.record_release()
            metadata = accountant.metadata()
            metadata["dp_total_rounds"] = str(dp_config.total_rounds)

        data = Struct()
        data.CopyFrom(msComm.data)
        data.update({"embeddings": noised})
        return data, metadata

    except Exception as e:
        logger.error(f"Differential privacy failed, withholding embeddings: {e}")
        return Struct(), {"dp_applied": "0", "dp_error": str(e)}


# ---  DYNAMOS Interface code At the Bottom --------

def request_handler(msComm: msCommTypes.MicroserviceCommunication,
                    ctx: Context = None):
    signal_wait(wait_for_setup_event, wait_for_setup_condition)

    try:
        request = rabbitTypes.Request()
        msComm.original_request.Unpack(request)
    except Exception as e:
        logger.error(f"Unexpected original request received: {e}")
        forward(msComm)
        return Empty()

    if request.type == "vflShutdownRequest":
        logger.info("Received vflShutdownRequest, shutting down service.")
        forward(msComm)
        signal_continuation(stop_event, stop_microservice_condition)
        return Empty()

    steward = os.getenv("DATA_STEWARD_NAME", "").lower()

    if steward == "server":
        forward(msComm)
    elif request.type == "vflPingRequest":
        # Lets the gateway verify this stage is in the chain before round 0
        forward(msComm, metadata={"dp_stage": "1"})
    elif request.type == "vflTrainRequest":
        data, metadata = privatise(msComm, request)
        forward(msComm, data, metadata)
    else:
        forward(msComm)

    return Empty()


def main():
    global ms_config

    ms_config = NewConfiguration(
        config.service_name, config.grpc_addr, request_handler)

    signal_continuation(wait_for_setup_event, wait_for_setup_condition)

    try:
        signal_wait(stop_event, stop_microservice_condition)
    except KeyboardInterrupt:
        logger.debug("KeyboardInterrupt received, stopping server...")
        signal_continuation(stop_event, stop_microservice_condition)

    # vfl-dp is the last service of the chain, so it owns stopping the sidecar's RabbitMQ consumer
    if ms_config.last_service and ms_config.next_client:
        try:
            ms_config.next_client.rabbit.stop()
        except Exception as e:
            logger.error(f"Could not stop the RabbitMQ consumer: {e}")

    ms_config.stop(2)
    logger.debug(f"Exiting {config.service_name}")
    sys.exit(0)

# ---  END DYNAMOS Interface code At the Bottom -----------------


if __name__ == "__main__":
    main()
