"""Evaluate a gateway-exported VFL model against a labeled Titanic CSV."""

import argparse
import json
import sys

import numpy as np
import pandas as pd
import torch
from torch import nn

from titanic_preprocessing import create_features


def load_linear(model, architecture, outputs, inputs):
    if model["architecture"] != architecture:
        raise ValueError(f"unsupported model architecture: {model['architecture']}")
    layer = nn.Linear(inputs, outputs)
    state = {}
    for name in ("fc.weight", "fc.bias"):
        parameter = model["state_dict"][name]
        if parameter["dtype"] != "float32":
            raise ValueError(f"unsupported parameter dtype for {name}")
        values = np.asarray(parameter["values"], dtype=np.float32)
        if list(values.shape) != parameter["shape"] or not np.isfinite(values).all():
            raise ValueError(f"invalid parameter {name}")
        state[name.removeprefix("fc.")] = torch.from_numpy(values)
    layer.load_state_dict(state, strict=True)
    layer.eval()
    return layer


def predict(models, features):
    if models["version"] != 1:
        raise ValueError("unsupported model export version")
    order = models["client_order"]
    clients = models["clients"]
    if not order or len(order) != len(set(order)) or set(order) != set(clients):
        raise ValueError("invalid client order")

    dummy_prefixes = ("Sex_", "Pclass_", "Embarked_", "Title_", "Cabin_", "Age_")
    embeddings = []
    with torch.no_grad():
        for name in order:
            model = clients[name]
            names = model["feature_names"]
            if not names or len(names) != len(set(names)):
                raise ValueError(f"invalid feature names for {name}")
            missing = [column for column in names if column not in features]
            if any(not column.startswith(dummy_prefixes) for column in missing):
                raise ValueError(f"missing non-categorical features for {name}: {missing}")
            values = features.reindex(columns=names, fill_value=0).to_numpy(dtype=np.float64)
            mean = np.asarray(model["scaler"]["mean"], dtype=np.float64)
            scale = np.asarray(model["scaler"]["scale"], dtype=np.float64)
            if mean.shape != (len(names),) or scale.shape != mean.shape or not np.isfinite(mean).all() or not np.isfinite(scale).all() or (scale <= 0).any():
                raise ValueError(f"invalid scaler for {name}")
            transformed = (values - mean) / scale
            if not np.isfinite(transformed).all():
                raise ValueError(f"non-finite validation features for {name}")
            layer = load_linear(model, "client_linear_v1", 4, len(names))
            embeddings.append(layer(torch.from_numpy(transformed.astype(np.float32))))

        server = load_linear(models["server"], "server_linear_sigmoid_v1", 1, 4 * len(order))
        probabilities = torch.sigmoid(server(torch.cat(embeddings, dim=1)))
    return probabilities.squeeze(1).numpy()


def evaluate(status, dataset):
    if status.get("status") != "done":
        raise ValueError("training status is not done")
    raw = pd.read_csv(dataset)
    if "Survived" not in raw:
        raise ValueError("validation dataset has no Survived labels")
    if "Unnamed: 0" not in raw:
        raw["Unnamed: 0"] = raw.index
    valid = raw.dropna(subset=["Embarked", "Fare"]).copy()
    if valid.empty:
        raise ValueError("validation dataset has no usable rows")
    labels = pd.to_numeric(valid.pop("Survived"), errors="raise").to_numpy()
    if not np.isin(labels, [0, 1]).all():
        raise ValueError("Survived labels must be 0 or 1")
    features = create_features(valid)
    predicted = (predict(status["models"], features) > 0.5).astype(int)

    return {
        "rows": len(labels),
        "excluded_rows": len(raw) - len(labels),
        "accuracy": float(np.mean(predicted == labels)),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("status_json", help="completed /getTrainingStatus JSON file")
    parser.add_argument("dataset_csv", help="labeled Titanic validation CSV")
    args = parser.parse_args()
    try:
        with open(args.status_json, encoding="utf-8") as file:
            status = json.load(file)
        result = evaluate(status, args.dataset_csv)
    except (OSError, KeyError, TypeError, ValueError, RuntimeError) as error:
        print(f"Validation failed: {error}", file=sys.stderr)
        return 1
    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
