import parser from 'cron-parser';

import {CronWorkflow} from './models';

export function getNextScheduledTime(schedule: string, tz: string): Date {
    let out: Date;
    try {
        out = parser.parseExpression(schedule, {utc: !tz, tz}).next().toDate();
    } catch (e) {
        // Do nothing
    }
    return out;
}

// A hashed schedule uses `H` in at least one field, e.g. `H H * * *`. The controller resolves it
// from the name and namespace of the CronWorkflow, so it cannot be parsed here.
export function isHashedSchedule(schedule: string): boolean {
    return schedule.split(/\s+/).some(field => field.split(',').some(item => item.startsWith('H')));
}

// getResolvedSchedules returns the schedules the CronWorkflow runs on, i.e. with every `H` resolved.
// The status is keyed by the configured schedule, so an edited schedule falls back to itself rather
// than to the resolution of the schedule it replaced.
export function getResolvedSchedules(wf: CronWorkflow): string[] {
    const resolved = wf.status?.resolvedSchedules;
    return (wf.spec.schedules ?? []).map(schedule => resolved?.[schedule] ?? schedule);
}
