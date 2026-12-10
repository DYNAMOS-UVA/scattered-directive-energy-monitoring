"""JSON-safe snapshots of the small PyTorch models used by VFL."""

import numpy as np


def export_model(model, architecture):
    state = {}
    for name, tensor in model.state_dict().items():
        array = tensor.detach().cpu().numpy()
        if not np.isfinite(array).all():
            raise ValueError(f"model parameter {name} contains non-finite values")
        state[name] = {
            "dtype": str(array.dtype),
            "shape": list(array.shape),
            "values": array.tolist(),
        }
    return {"architecture": architecture, "state_dict": state}


def export_scaler(scaler):
    if not np.isfinite(scaler.mean_).all() or not np.isfinite(scaler.scale_).all():
        raise ValueError("scaler contains non-finite values")
    return {"mean": scaler.mean_.tolist(), "scale": scaler.scale_.tolist()}
