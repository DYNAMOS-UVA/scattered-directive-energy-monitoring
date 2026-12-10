import importlib.util
import json
import os
from pathlib import Path
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

import numpy as np
import pandas as pd
import torch
from google.protobuf.json_format import MessageToDict
from google.protobuf.struct_pb2 import Struct

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "scripts"))
sys.path.insert(0, str(ROOT / "python" / "vfl-train"))
sys.path.insert(0, str(ROOT / "python" / "vfl-dp"))
sys.path.insert(0, str(ROOT / "python" / "dynamos-python-lib"))
sys.path.insert(0, str(ROOT / "python" / "dynamos-python-lib" / "protofiles"))

import microserviceCommunication_pb2 as ms_types  # noqa: E402
import rabbitMQ_pb2 as rabbit_types  # noqa: E402
from titanic_preprocessing import create_features  # noqa: E402
from validate_vfl_model import evaluate, predict  # noqa: E402


def load_service(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


client_service = load_service("vfl_client_service", ROOT / "python" / "vfl-train" / "main.py")
server_service = load_service("vfl_server_service", ROOT / "python" / "vfl-train-model" / "main.py")
dp_service = load_service("vfl_dp_service", ROOT / "python" / "vfl-dp" / "main.py")


def service_response(service, steward, request_type):
    captured = Struct()

    def send_data(message, data, metadata):
        captured.CopyFrom(data)

    request = rabbit_types.Request(type=request_type)
    communication = ms_types.MicroserviceCommunication()
    communication.original_request.Pack(request)
    config = SimpleNamespace(next_client=SimpleNamespace(ms_comm=SimpleNamespace(send_data=send_data)))
    with patch.object(service, "ms_config", config), patch.object(service, "signal_wait"), \
            patch.dict(os.environ, {"DATA_STEWARD_NAME": steward}):
        service.request_handler(communication)
    return MessageToDict(captured)


def request_export(service, steward):
    return service_response(service, steward, "vflExportModelRequest")["model"]


class ModelExportTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        torch.manual_seed(7)
        paths = ROOT / "python" / "vfl-train" / "datasets"
        cls.names = ["clientone", "clientthree", "clienttwo"]
        cls.clients = {
            name: client_service.VFLClient(pd.read_csv(paths / f"{name}Data.csv"))
            for name in cls.names
        }
        labels = pd.read_csv(ROOT / "python" / "vfl-train-model" / "datasets" / "outcomeData.csv")
        cls.server = server_service.VFLServer(labels)
        for _ in range(2):
            embeddings = [
                client_service.deserialise_array(cls.clients[name].train_model())
                for name in cls.names
            ]
            result = MessageToDict(cls.server.aggregate_fit(embeddings))
            for name, gradient in zip(cls.names, result["gradients"]):
                client = cls.clients[name]
                client.create_optimiser(0.05)
                client.gradient_descent(client_service.deserialise_array(gradient))

    def snapshot(self):
        clients = {}
        for name in self.names:
            with patch.object(client_service, "vfl_client", self.clients[name], create=True):
                clients[name] = request_export(client_service, name)
        with patch.object(server_service, "vfl_server", self.server):
            server = request_export(server_service, "server")
        return json.loads(json.dumps({
            "version": 1, "completed_rounds": 2, "client_order": self.names,
            "clients": clients, "server": server,
        }))

    def test_roundtrip_predictions_and_validation(self):
        raw = pd.read_csv(ROOT / "python" / "vfl-data" / "train.csv").iloc[:8].copy()
        raw["Unnamed: 0"] = raw.index
        raw.loc[raw.index[0], "Fare"] = np.nan
        valid = raw.dropna(subset=["Embarked", "Fare"]).copy()
        labels = valid.pop("Survived").to_numpy()
        features = create_features(valid)
        snapshot = self.snapshot()

        with torch.no_grad():
            embeddings = []
            for name in self.names:
                client = self.clients[name]
                inputs = features.reindex(columns=client.feature_names, fill_value=0)
                inputs = client.scaler.transform(inputs)
                embeddings.append(client.model(torch.tensor(inputs, dtype=torch.float32)))
            expected = self.server.model(torch.cat(embeddings, dim=1)).squeeze(1).numpy()
        np.testing.assert_allclose(predict(snapshot, features), expected, rtol=1e-6, atol=1e-7)

        with tempfile.TemporaryDirectory() as directory:
            csv_path = Path(directory) / "validation.csv"
            raw.to_csv(csv_path, index=False)
            result = evaluate({"status": "done", "models": snapshot}, csv_path)
        self.assertEqual(result["excluded_rows"], 1)
        self.assertEqual(result["rows"], len(labels))
        self.assertAlmostEqual(result["accuracy"], np.mean((expected > 0.5) == labels))

    def test_missing_component_and_bad_scaler_are_rejected(self):
        snapshot = self.snapshot()
        features = pd.DataFrame()
        snapshot["clients"].pop(self.names[0])
        with self.assertRaisesRegex(ValueError, "client order"):
            predict(snapshot, features)
        snapshot = self.snapshot()
        snapshot["clients"][self.names[0]]["scaler"]["scale"][0] = 0
        features = pd.DataFrame({name: [0] for model in snapshot["clients"].values()
                                 for name in model["feature_names"]})
        with self.assertRaisesRegex(ValueError, "invalid scaler"):
            predict(snapshot, features)

    def test_service_reports_export_and_gradient_errors(self):
        broken = client_service.VFLClient(pd.DataFrame({"x": [1.0, 2.0]}))
        with torch.no_grad():
            broken.model.fc.weight[0, 0] = float("nan")
        with patch.object(client_service, "vfl_client", broken, create=True):
            exported = service_response(client_service, "clientone", "vflExportModelRequest")
            updated = service_response(client_service, "clientone", "vflGradientDescentRequest")
        self.assertIn("model_export_error", exported)
        self.assertNotIn("model", exported)
        self.assertIn("training_error", updated)

    def test_export_passes_through_dp_stage(self):
        captured = Struct()
        config = SimpleNamespace(next_client=SimpleNamespace(
            ms_comm=SimpleNamespace(send_data=lambda message, data, metadata: captured.CopyFrom(data))))
        communication = ms_types.MicroserviceCommunication()
        communication.original_request.Pack(rabbit_types.Request(type="vflExportModelRequest"))
        communication.data.update({"model": {"architecture": "client_linear_v1"}})
        with patch.object(dp_service, "ms_config", config), patch.object(dp_service, "signal_wait"), \
                patch.dict(os.environ, {"DATA_STEWARD_NAME": "clientone"}):
            dp_service.request_handler(communication)
        self.assertEqual(MessageToDict(captured)["model"]["architecture"], "client_linear_v1")


if __name__ == "__main__":
    unittest.main()
