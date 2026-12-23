-- CPU and network are differences between two readings, so the first reading of
-- a container has neither. They are null then, where they used to be a zero that
-- looked like an idle minute.
alter table slot_minute
    alter column cpu_millicores drop not null, alter column cpu_millicores drop default,
    alter column net_rx_bytes drop not null, alter column net_rx_bytes drop default,
    alter column net_tx_bytes drop not null, alter column net_tx_bytes drop default;
alter table slot_hour
    alter column cpu_avg drop not null, alter column cpu_avg drop default,
    alter column cpu_max drop not null, alter column cpu_max drop default,
    alter column net_rx_bytes drop not null, alter column net_rx_bytes drop default,
    alter column net_tx_bytes drop not null, alter column net_tx_bytes drop default;
