logging.level: error
{%- if extra_vars is defined and extra_vars.max_procs is defined %}
max_procs: {{ extra_vars.max_procs | default(1, true) }}
{%- else %}
max_procs: 1
{%- endif %}
# Note: modifying output.bkpipe_multi (reliable_mode / rate_limit / startup_wait_agent) requires restarting the plugin process (SIGUSR1 reload only updates task configs).
output.bkpipe_multi:
  endpoint: {{ plugin_path.endpoint }}
{%- if nodeman is defined %}
  hostip: {{ nodeman.host.inner_ip }}
{% else %}
  hostip: {{ cmdb_instance.host.bk_host_innerip }}
{%- endif %}
  cloudid: {{ cmdb_instance.host.bk_cloud_id[0].id if cmdb_instance.host.bk_cloud_id is iterable and cmdb_instance.host.bk_cloud_id is not string else cmdb_instance.host.bk_cloud_id }}
{%- if extra_vars is defined and extra_vars.gse_reliable_mode is defined %}
  reliable_mode: {{ extra_vars.gse_reliable_mode | lower }}
{%- else %}
  reliable_mode: false
{%- endif %}
{%- if extra_vars is defined and extra_vars.gse_startup_wait_agent is defined %}
  startup_wait_agent: {{ extra_vars.gse_startup_wait_agent | lower }}
{%- endif %}
{%- if extra_vars is defined and extra_vars.gse_retrymaxinterval is defined %}
  retrymaxinterval: "{{ extra_vars.gse_retrymaxinterval }}"
{%- endif %}
{%- if extra_vars is defined and extra_vars.gse_dialtimeout is defined %}
  dialtimeout: "{{ extra_vars.gse_dialtimeout }}"
{%- endif %}
{%- if extra_vars is defined and (
  (extra_vars.gse_bytes_per_sec is defined and extra_vars.gse_bytes_per_sec is not none) or
  (extra_vars.gse_recovery_bytes_per_sec is defined and extra_vars.gse_recovery_bytes_per_sec is not none) or
  (extra_vars.gse_burst_bytes is defined and extra_vars.gse_burst_bytes is not none) or
  (extra_vars.gse_qps is defined and extra_vars.gse_qps is not none) or
  (extra_vars.gse_recovery_exit_idle_window is defined and extra_vars.gse_recovery_exit_idle_window is not none) or
  (extra_vars.gse_recovery_backlog_threshold_bytes is defined and extra_vars.gse_recovery_backlog_threshold_bytes is not none) or
  (extra_vars.gse_recovery_max_duration is defined and extra_vars.gse_recovery_max_duration is not none)
) %}
  rate_limit:
{%- if extra_vars.gse_bytes_per_sec is defined and extra_vars.gse_bytes_per_sec is not none %}
    bytes_per_sec: {{ extra_vars.gse_bytes_per_sec }}
{%- endif %}
{%- if extra_vars.gse_recovery_bytes_per_sec is defined and extra_vars.gse_recovery_bytes_per_sec is not none %}
    recovery_bytes_per_sec: {{ extra_vars.gse_recovery_bytes_per_sec }}
{%- endif %}
{%- if extra_vars.gse_burst_bytes is defined and extra_vars.gse_burst_bytes is not none %}
    burst_bytes: {{ extra_vars.gse_burst_bytes }}
{%- endif %}
{%- if extra_vars.gse_qps is defined and extra_vars.gse_qps is not none %}
    qps: {{ extra_vars.gse_qps }}
{%- endif %}
{%- if extra_vars.gse_recovery_exit_idle_window is defined and extra_vars.gse_recovery_exit_idle_window is not none %}
    recovery_exit_idle_window: "{{ extra_vars.gse_recovery_exit_idle_window }}"
{%- endif %}
{%- if extra_vars.gse_recovery_backlog_threshold_bytes is defined and extra_vars.gse_recovery_backlog_threshold_bytes is not none %}
    recovery_backlog_threshold_bytes: {{ extra_vars.gse_recovery_backlog_threshold_bytes }}
{%- endif %}
{%- if extra_vars.gse_recovery_max_duration is defined and extra_vars.gse_recovery_max_duration is not none %}
    recovery_max_duration: "{{ extra_vars.gse_recovery_max_duration }}"
{%- endif %}
{%- endif %}

path.logs: {{ plugin_path.log_path }}
path.data: {{ plugin_path.data_path }}
path.pid: {{ plugin_path.pid_path }}

# Internal queue configuration for buffering events to be published.
queue:
  mem:
    events: 1024
    flush.min_events: 0
    flush.timeout: "1s"

# monitoring reporter.
xpack.monitoring.enabled: true
xpack.monitoring.bkpipe:
  bk_biz_id: {{ plugin_monitoring.get("bk_biz_id", 2) if plugin_monitoring else 2 | int }}
  dataid: 1100006
  task_dataid: 1100007
  period: "30s"

processors:
  - drop_event:
      when:
        not:
          has_fields: ["dataid"]

bkunifylogbeat.eventdataid: -1
bkunifylogbeat.registry.flush: "10s"
bkunifylogbeat.host_id_path: {{ plugin_path.host_id }}
bkunifylogbeat.multi_config:
  - path: {{ plugin_path.subconfig_path }}
    file_pattern: "*.conf"
  - path: {{ plugin_path.subconfig_path }}\bcs
    file_pattern: "*.conf"
{%- if extra_vars is defined and extra_vars.file_identifier is defined %}
bkunifylogbeat.file_identifier: {{ extra_vars.file_identifier | default("inode", true) }}
{%- else %}
bkunifylogbeat.file_identifier: "inode"
{%- endif %}
{%- if extra_vars is defined and extra_vars.adaptive_scan_enabled is defined %}
bkunifylogbeat.adaptive_scan.enabled: {{ extra_vars.adaptive_scan_enabled | lower }}
{%- else %}
bkunifylogbeat.adaptive_scan.enabled: false
{%- endif %}

{% if cmdb_instance.host.bk_cpu and cmdb_instance.host.bk_mem %}
{%- set resource_limit = resource_limit | default({}) -%}
resource_limit:
  enabled: true
  cpu: {{
    [
      [
        cmdb_instance.host.bk_cpu * resource_limit.get('cpu', {}).get('percentage', 0.1),
        resource_limit.get('cpu', {}).get('min', 0.1)
      ] | max,
      resource_limit.get('cpu', {}).get('max', 4)
    ] | min
  }}
  mem: {{
    [
      [
        cmdb_instance.host.bk_mem * resource_limit.get('mem', {}).get('percentage', 0.1),
        resource_limit.get('mem', {}).get('min', 100)
      ] | max,
        resource_limit.get('mem', {}).get('max', 4096)
    ] | min | int
  }}
{% endif %}

seccomp:
  enabled: false
