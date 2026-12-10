"""Feature engineering shared by Titanic training and validation."""

import numpy as np
import pandas as pd


def bin_age(age_series):
    bins = [-np.inf, 18, 60, np.inf]
    labels = ["Child", "Adult", "Elderly"]
    return (
        pd.cut(age_series, bins=bins, labels=labels, right=True)
        .astype(str)
        .replace("nan", "Unknown")
    )


def _extract_title(name_series):
    titles = name_series.str.extract(" ([A-Za-z]+)\\.", expand=False)
    rare_titles = {
        "Lady", "Countess", "Capt", "Col", "Don", "Dr", "Major",
        "Rev", "Sir", "Jonkheer", "Dona",
    }
    titles = titles.replace(list(rare_titles), "Rare")
    return titles.replace({"Mlle": "Miss", "Ms": "Miss", "Mme": "Mrs"})


def create_features(df):
    df["Age"] = bin_age(pd.to_numeric(df["Age"], errors="coerce"))
    df["Cabin"] = df["Cabin"].str[0].fillna("Unknown")
    df["Title"] = _extract_title(df["Name"])
    df.drop(columns=["PassengerId", "Name", "Ticket"], inplace=True)
    return pd.get_dummies(
        df, columns=["Sex", "Pclass", "Embarked", "Title", "Cabin", "Age"]
    )
