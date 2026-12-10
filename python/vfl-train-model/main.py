import pandas as pd
import numpy as np
import sys
import os
import json
import torch
import torch.nn as nn
import torch.optim as optim
from google.protobuf.struct_pb2 import Struct
from dynamos.ms_init import NewConfiguration
from dynamos.signal_flow import signal_continuation, signal_wait
from dynamos.logger import InitLogger
from dynamos.model_export import export_model
import rabbitMQ_pb2 as rabbitTypes

from google.protobuf.empty_pb2 import Empty
import microserviceCommunication_pb2 as msCommTypes
import threading
from opentelemetry.context.context import Context

np.set_printoptions(threshold=sys.maxsize)

# --- DYNAMOS Interface code At the TOP ---------------------------
if os.getenv('ENV') == 'PROD':
    import config_prod as config
else:
    import config_local as config

logger = InitLogger()
# tracer = InitTracer(config.service_name, config.tracing_host)

# Events to start the shutdown of this Microservice, can be used to call 'signal_shutdown'
stop_event = threading.Event()
stop_microservice_condition = threading.Condition()

# Events to make sure all services have started before starting to process a message
# Might be overkill, but good practice
wait_for_setup_event = threading.Event()
wait_for_setup_condition = threading.Condition()

ms_config = None
vfl_server = None

SERVER_CHECKPOINT_PATH = "server_checkpoint.pth"

# --- END DYNAMOS Interface code At the TOP ----------------------

# ---- LOCAL TEST SETUP OPTIONAL!

# Go into local test code with flag '-t'
# parser = argparse.ArgumentParser()
# parser.add_argument("-t", "--test", action='store_true')
# args = parser.parse_args()
# test = args.test

# --------------------------------


def load_data(file_path):
    DATA_STEWARD_NAME = os.getenv("DATA_STEWARD_NAME").lower()

    file_name = f"{file_path}/outcomeData.csv"

    if DATA_STEWARD_NAME == "":
        logger.error("DATA_STEWARD_NAME not set.")
        file_name = f"{file_path}Data.csv"

    try:
        data = pd.read_csv(file_name, delimiter=',')
        logger.debug("after read csv")
    except FileNotFoundError:
        logger.error(f"CSV file for table {file_name} not found.")
        return None

    return data


def serialise_array(array):
    return json.dumps([
        str(array.dtype),
        array.tobytes().decode("latin1"),
        array.shape])


def deserialise_array(string, hook=None):
    encoded_data = json.loads(string, object_pairs_hook=hook)
    dataType = np.dtype(encoded_data[0])
    dataArray = np.frombuffer(encoded_data[1].encode("latin1"), dataType)

    if len(encoded_data) > 2:
        return dataArray.reshape(encoded_data[2])

    return dataArray


def optional_field(request, name):
    """Returns the field of the request data, or None when it is not sent."""
    if name in request.data:
        return request.data[name]
    return None


class ServerModel(nn.Module):
    def __init__(self, input_size):
        super(ServerModel, self).__init__()
        self.fc = nn.Linear(input_size, 1)
        self.sigmoid = nn.Sigmoid()

    def forward(self, x):
        x = self.fc(x)
        return self.sigmoid(x)


class VFLServer():
    def __init__(self, data):
        self.intermediate_neurons = 4
        self.nof_clients = 3

        self._update_model()
        self.criterion = nn.BCELoss()
        self.all_labels = torch.tensor(
            data["Survived"].values).float().unsqueeze(1)
        self.labels = self.all_labels
        self.rng = np.random.default_rng()

        # Overlap-FedBCD runs local steps in the background while the next
        # round is aggregated, so every use of the model takes the lock.
        self.lock = threading.Lock()
        self.update_thread = None
        self.update_accuracies = []
        self.update_error = None

    def sample_batch(self, size):
        """Picks the rows for one FedBCD round. The labels follow in aggregate_fit."""
        total = len(self.all_labels)
        if not 1 <= size <= total:
            raise ValueError(f"sample_batch_size must be between 1 and {total}, got {size}")
        return self.rng.choice(total, size=size, replace=False)

    def select_rows(self, indexes=None):
        """Uses the labels of the sampled rows (FedBCD), or all labels (baseline)."""
        if indexes is None:
            self.labels = self.all_labels
        else:
            self.labels = self.all_labels[torch.tensor(indexes, dtype=torch.long)]

    def _update_model(self):
        self.model = ServerModel(self.intermediate_neurons * self.nof_clients)
        self.optimizer = optim.SGD(self.model.parameters(), lr=0.01)

    def aggregate_fit(self, results, backtrack=False, apply_update=True):
        """Computes the gradients for the client embeddings.

        Baseline (apply_update) also does one optimiser step and returns the
        accuracy. FedBCD does its server steps later, in local_update.
        """
        # A new client count replaces the model: background steps must finish first.
        if len(results) != self.nof_clients:
            self.join_update()
        with self.lock:
            return self._aggregate_fit(results, backtrack, apply_update)

    def _aggregate_fit(self, results, backtrack, apply_update):
        global server_configuration

        new_nof_clients = len(results)
        if new_nof_clients != self.nof_clients:
            print(f"Number of clients in results: {new_nof_clients}")
            print(f"Current number of clients: {self.nof_clients}")
            logger.info(f"Number of clients {new_nof_clients} does not match expected {self.nof_clients}, updating server architecture...")
            # TODO: update the architecture of the model
            self.update_server_model_architecture(new_nof_clients, backtrack)

        embedding_results = [torch.from_numpy(embedding.copy()) for embedding in results]
        embeddings_aggregated = torch.cat(embedding_results, dim=1)
        embedding_server = embeddings_aggregated.detach().requires_grad_()
        # Kept for the FedBCD local steps, which do not need its gradient.
        self.embeddings = embeddings_aggregated.detach()
        self.optimizer.zero_grad()
        output = self.model(embedding_server)
        loss = self.criterion(output, self.labels)
        loss.backward()

        if apply_update:
            self.optimizer.step()
            self.optimizer.zero_grad()

        grads = embedding_server.grad.split([4]*self.nof_clients, dim=1)
        np_gradients = [serialise_array(grad.numpy()) for grad in grads]

        if not apply_update:
            data = Struct()
            data.update({"gradients": np_gradients})
            return data

        with torch.no_grad():
            correct = 0
            output = self.model(embedding_server)
            predicted = (output > 0.5).float()

            correct += (predicted == self.labels).sum().item()

            accuracy = correct / len(self.labels) * 100

        data = Struct()
        data.update({"accuracy": accuracy, "gradients": np_gradients})

        logger.info(f"Accuracy achieved: {accuracy}")

        return data

    def local_update(self, embeddings=None, labels=None):
        """One FedBCD server step, by default on the embeddings of the last
        aggregate_fit. Returns the accuracy on the batch, measured before the step.
        """
        embeddings = self.embeddings if embeddings is None else embeddings
        labels = self.labels if labels is None else labels

        with self.lock:
            output = self.model(embeddings)
            loss = self.criterion(output, labels)

            self.optimizer.zero_grad()
            loss.backward()
            self.optimizer.step()

        with torch.no_grad():
            predicted = (output > 0.5).float()
            correct = (predicted == labels).sum().item()

        return correct / len(labels) * 100

    def local_updates(self, steps, embeddings=None, labels=None):
        return [self.local_update(embeddings, labels) for _ in range(steps)]

    def start_local_updates(self, steps):
        """Runs the local steps in the background. They use this round's
        embeddings and labels, also when the next round's aggregate_fit has
        replaced them. The caller first waits for the previous steps."""
        embeddings, labels = self.embeddings, self.labels

        def run():
            try:
                self.update_accuracies = self.local_updates(steps, embeddings, labels)
            except Exception as e:
                logger.error(f"Background local steps failed: {e}")
                self.update_error = str(e)

        self.update_thread = threading.Thread(target=run)
        self.update_thread.start()

    def join_update(self):
        """Waits for the background steps. Their accuracies stay for wait_for_update."""
        if self.update_thread is not None:
            self.update_thread.join()
            self.update_thread = None

    def wait_for_update(self):
        """Waits for the background steps and returns their accuracies. Raises
        when they failed, so the next reply reports the error."""
        self.join_update()
        accuracies, self.update_accuracies = self.update_accuracies, []
        error, self.update_error = self.update_error, None
        if error is not None:
            raise RuntimeError(f"background local steps failed: {error}")
        return accuracies
    
    def shrink_server_model(self, new_clients_no, backtrack):
        """
        Creates a new ServerModel with fewer input neurons and copies over the trained weights
        from the old model for the first new_input_size neurons.
        """
        if backtrack and new_clients_no==2:  # for now hardcoded to work only when reducing size from 3 to 2 clients
            # save model state to file
            logger.info("Saving server state before shrinking...")
            self.save_state(SERVER_CHECKPOINT_PATH)
        self.nof_clients = new_clients_no
        # Create the new model
        # note: this is a completely new model with random weights
        self._update_model()
    
    def expand_server_model(self, new_clients_no, backtrack):
        """
        Creates a new ServerModel with fewer input neurons and copies over the trained weights
        from the old model for the first new_input_size neurons.
        """
        self.nof_clients = new_clients_no
        if backtrack and self.nof_clients==3:  # for now hardcoded to work only for 3 clients
            # save model state to file
            self._update_model()
            logger.info("Loading previous server state...")
            self.load_state(SERVER_CHECKPOINT_PATH)
        else:
            # Create the new model
            # note: this is a completely new model with random weights
            self._update_model()
    
    def update_server_model_architecture(self, new_clients_no, backtrack):
        if new_clients_no == self.nof_clients:
            # No change needed
            logger.debug("Number of clients unchanged, no model architecture update needed.")
        
        if new_clients_no < self.nof_clients:
            logger.info(f"Number of clients decreased from {self.nof_clients} to {new_clients_no}, shrinking model.")
            self.shrink_server_model(new_clients_no, backtrack)
        
        if new_clients_no > self.nof_clients:
            logger.info(f"Number of clients increased from {self.nof_clients} to {new_clients_no}, expanding model.")
            self.expand_server_model(new_clients_no, backtrack)

    def save_state(self, filepath):
        """Save the state dicts for both model and optimizer to disk."""
        torch.save({
            'model_state_dict': self.model.state_dict(),
            'optimizer_state_dict': self.optimizer.state_dict()
        }, filepath)
        print(f"Server state saved to {filepath}")

    def load_state(self, filepath):
        """Load the state dicts for both model and optimizer from disk."""
        state = torch.load(filepath)
        self.model.load_state_dict(state['model_state_dict'])
        self.optimizer.load_state_dict(state['optimizer_state_dict'])
        print(f"Server state loaded from {filepath}")

#region Request handlers


def handleAggregateRequest(msComm):
    global ms_config
    global vfl_server

    request = rabbitTypes.Request()
    msComm.original_request.Unpack(request)

    backtrack = False
    try:
        training_backtrack_flag = request.data["trainingBacktrack"]
        logger.debug(f"Training backtrack flag: {training_backtrack_flag}")
        logger.debug(f"Training backtrack flag: {type(training_backtrack_flag)}")
        if training_backtrack_flag.number_value == 1:
            backtrack = True
            logger.debug(f"Training backtrack flag is 'True'")
    except Exception as e:
        logger.warning(f"Error when retrieving training backtrack flag: {e}")

    # TODO: Fetch model from PVC if not loaded yet
    # try:
    #     data = request.data["model_state"].string_value
    #     clients_model_state += [data]
    # except Exception as e:
    #     logger.error(
    #         f"Errored when deserialising client model state: {e}")

    try:
        embeddings_data = request.data["embeddings"]
        clients_embeddings = [deserialise_array(
            embeddings.string_value) for embeddings in embeddings_data.list_value.values]

        indexes = optional_field(request, "sample_batch_indexes")
        vfl_server.select_rows(
            None if indexes is None else deserialise_array(indexes.string_value))

        apply_update = optional_field(request, "apply_update")
        apply_update = True if apply_update is None else apply_update.bool_value

        data = vfl_server.aggregate_fit(clients_embeddings, backtrack, apply_update)
    except Exception as e:
        logger.error(f"Server training failed: {e}")
        data = Struct()
        data.update({"training_error": str(e)})

    ms_config.next_client.ms_comm.send_data(msComm, data, {})


def handleSampleBatchRequest(msComm, request):
    data = Struct()
    try:
        size = int(request.data["sample_batch_size"].number_value)
        indexes = vfl_server.sample_batch(size)
        data.update({"sample_batch_indexes": serialise_array(indexes)})
    except Exception as e:
        logger.error(f"Errored when sampling a batch: {e}")
        data.update({"error": str(e)})

    ms_config.next_client.ms_comm.send_data(msComm, data, {})


def handleLocalUpdateRequest(msComm, request):
    steps = optional_field(request, "communication_frequency")
    steps = 1 if steps is None else max(1, int(steps.number_value))
    in_background = optional_field(request, "async_update")
    in_background = in_background is not None and in_background.bool_value

    # Overlap-FedBCD: the steps of the previous round can still run in the
    # background. Their accuracies come back with this reply.
    data = Struct()
    try:
        data.update({"previous_accuracies": vfl_server.wait_for_update()})
        if in_background:
            vfl_server.start_local_updates(steps)
        else:
            data.update({"accuracies": vfl_server.local_updates(steps)})
    except Exception as e:
        logger.error(f"Server local update failed: {e}")
        data.update({"training_error": str(e)})

    ms_config.next_client.ms_comm.send_data(msComm, data, {})


#region DYNAMOS interface

def request_handler(msComm: msCommTypes.MicroserviceCommunication,
                    ctx: Context = None):
    global ms_config

    logger.info(f"Received original request type: {msComm.request_type}")

    # Ensure all connections have finished setting up before processing data
    signal_wait(wait_for_setup_event, wait_for_setup_condition)

    try:
        request = rabbitTypes.Request()
        msComm.original_request.Unpack(request)
    except Exception as e:
        logger.error(f"Unexpected original request received: {e}")
        ms_config.next_client.ms_comm.send_data(msComm, msComm.data, {})
        return Empty()

    DATA_STEWARD_NAME = os.getenv("DATA_STEWARD_NAME").lower()

    if DATA_STEWARD_NAME != "server":
        if request.type == "vflShutdownRequest":
            logger.info(
                "Received vflShutdownRequest, shutting down service.")
            ms_config.next_client.ms_comm.send_data(msComm, msComm.data, {})
            signal_continuation(stop_event, stop_microservice_condition)
        else:
            logger.info("This is the server (not client), relaying request.")
            ms_config.next_client.ms_comm.send_data(msComm, msComm.data, {})

    else:
        if request.type == "vflAggregateRequest":
            logger.info("Received a vflAggregateRequest.")
            handleAggregateRequest(msComm)

        elif request.type == "vflSampleBatchRequest":
            logger.info("Received a vflSampleBatchRequest.")
            handleSampleBatchRequest(msComm, request)

        elif request.type == "vflLocalUpdateRequest":
            logger.info("Received a vflLocalUpdateRequest.")
            handleLocalUpdateRequest(msComm, request)

        elif request.type == "vflPingRequest":
            logger.info("Received a vflPingRequest.")
            ms_config.next_client.ms_comm.send_data(msComm, msComm.data, {})

        elif request.type == "vflExportModelRequest":
            data = Struct()
            try:
                data.update({"model": export_model(vfl_server.model, "server_linear_sigmoid_v1")})
            except Exception as e:
                logger.error(f"Model export failed: {e}")
                data.update({"model_export_error": str(e)})
            ms_config.next_client.ms_comm.send_data(msComm, data, {})

        elif request.type == "vflShutdownRequest":
            logger.info("Received a vflShutdownRequest.")
            ms_config.next_client.ms_comm.send_data(msComm, msComm.data, {})
            signal_continuation(stop_event, stop_microservice_condition)

        return Empty()

#endregion

def main():
    global config
    global ms_config
    global vfl_server

    data = load_data(config.dataset_filepath)
    vfl_server = VFLServer(data)

    ms_config = NewConfiguration(
        config.service_name, config.grpc_addr, request_handler)

    # Signal the message handler that all connections have been created
    signal_continuation(wait_for_setup_event, wait_for_setup_condition)

    # Wait for the end of processing to shutdown this Microservice
    try:
        signal_wait(stop_event, stop_microservice_condition)

    except KeyboardInterrupt:
        logger.debug("KeyboardInterrupt received, stopping server...")
        signal_continuation(stop_event, stop_microservice_condition)

    ms_config.stop(2)
    logger.debug(f"Exiting {config.service_name}")
    sys.exit(0)

# ---  END DYNAMOS Interface code At the Bottom -----------------


if __name__ == "__main__":
    main()
