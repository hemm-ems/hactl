"""Run HA's own 5-minute statistics compile for a given period, on demand."""

from homeassistant.components.recorder import get_instance
from homeassistant.components.recorder.tasks import StatisticsTask
from homeassistant.util import dt as dt_util


def setup(hass, config):
    """Register `stats_compile.compile` (data: start, a 5-minute boundary)."""

    def compile_period(call):
        start = dt_util.as_utc(dt_util.parse_datetime(call.data["start"]))
        get_instance(hass).queue_task(StatisticsTask(start, False))

    hass.services.register("stats_compile", "compile", compile_period)
    return True
