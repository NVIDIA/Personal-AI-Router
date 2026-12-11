"""Exception types of the mf_router module."""


class MFError(Exception):
    """Base class for every error raised by mf_router."""


class UnknownModelError(MFError):
    """A candidate model has no trained vector in the loaded weights."""


class WeightsMismatchError(MFError):
    """The loaded weights do not fit the models or registry in use."""


class DataError(MFError):
    """A queries or executions table violates the schema."""


class ConfigError(MFError):
    """A YAML config or model registry file is invalid."""
