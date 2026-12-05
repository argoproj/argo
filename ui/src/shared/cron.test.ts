import {getResolvedSchedules, isHashedSchedule} from './cron';
import {CronWorkflow} from './models';

function cronWorkflow(schedules: string[], resolvedSchedules?: {[schedule: string]: string}): CronWorkflow {
    return {
        metadata: {
            name: 'my-cron-workflow',
            namespace: 'default'
        },
        spec: {schedules, workflowSpec: {}},
        status: resolvedSchedules ? {active: [], lastScheduledTime: null, resolvedSchedules} : undefined
    };
}

describe('isHashedSchedule', () => {
    test.each(['H * * * *', '* H * * *', 'H/15 * * * *', 'H(0-29)/10 * * * *', '0,H * * * *'])('%s is hashed', schedule => {
        expect(isHashedSchedule(schedule)).toBe(true);
    });

    test.each(['0 * * * *', '* * * * *', '@daily', '0 0 * * MON-FRI', '0 0 * * THU'])('%s is not hashed', schedule => {
        expect(isHashedSchedule(schedule)).toBe(false);
    });
});

describe('getResolvedSchedules', () => {
    it('uses the resolved schedules of the status', () => {
        expect(getResolvedSchedules(cronWorkflow(['H H * * *', '0 * * * *'], {'H H * * *': '9 6 * * *'}))).toEqual(['9 6 * * *', '0 * * * *']);
    });

    it('keeps a schedule which contains a comma itself separate', () => {
        expect(getResolvedSchedules(cronWorkflow(['H,30 * * * *'], {'H,30 * * * *': '9,30 * * * *'}))).toEqual(['9,30 * * * *']);
    });

    it('falls back to the configured schedules while the status is missing', () => {
        expect(getResolvedSchedules(cronWorkflow(['H H * * *']))).toEqual(['H H * * *']);
    });

    it('does not use the resolution of a schedule which has since been edited', () => {
        expect(getResolvedSchedules(cronWorkflow(['0 0 * * *'], {'H H * * *': '9 6 * * *'}))).toEqual(['0 0 * * *']);
    });
});
