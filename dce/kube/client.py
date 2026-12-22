"""Kubernetes API clients, created on first use (in-cluster config, else ~/.kube/config)."""

from __future__ import annotations

from functools import cache

from kubernetes import client, config


@cache
def _load() -> None:
    try:
        config.load_incluster_config()
    except config.ConfigException:
        config.load_kube_config()


def batch() -> client.BatchV1Api:
    _load()
    return client.BatchV1Api()


def core() -> client.CoreV1Api:
    _load()
    return client.CoreV1Api()


def custom() -> client.CustomObjectsApi:
    _load()
    return client.CustomObjectsApi()
