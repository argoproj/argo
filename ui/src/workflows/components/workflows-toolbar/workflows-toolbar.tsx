import {NotificationType} from 'argo-ui/src/components/notifications/notifications';
import * as React from 'react';
import {useContext, useMemo} from 'react';

import {Context} from '../../../shared/context';
import {isArchivedWorkflow, Workflow} from '../../../shared/models';
import {services} from '../../../shared/services';
import * as Actions from '../../../shared/workflow-operations-map';
import {WorkflowOperation, WorkflowOperationAction, WorkflowOperationName} from '../../../shared/workflow-operations-map';

import './workflows-toolbar.scss';

interface WorkflowsToolbarProps {
    selectedWorkflows: Map<string, Workflow>;
    disabledActions: Actions.OperationDisabled;
    clearSelection: () => void;
    loadWorkflows: () => void;
}

interface WorkflowsOperation extends WorkflowOperation {
    isDisabled: boolean;
    action: () => Promise<any>;
}

export function WorkflowsToolbar(props: WorkflowsToolbarProps) {
    const {popup, notifications} = useContext(Context);
    const numberSelected = props.selectedWorkflows.size;

    const operations = useMemo<WorkflowsOperation[]>(() => {
        const actions: any = Actions.WorkflowOperationsMap;

        return Object.keys(actions).map((actionName: WorkflowOperationName) => {
            const action = actions[actionName];
            return {
                title: action.title,
                iconClassName: action.iconClassName,
                isDisabled: props.disabledActions[actionName],
                action: async () => {
                    const confirmed = await popup.confirm('Confirm', `Are you sure you want to ${action.title.toLowerCase()} all selected workflows?`);
                    if (!confirmed) {
                        return;
                    }

                    let deleteArchived = false;
                    if (action.title === 'DELETE') {
                        // check if there are archived workflows to delete
                        for (const entry of props.selectedWorkflows) {
                            if (isArchivedWorkflow(entry[1])) {
                                deleteArchived = await popup.confirm('Confirm', 'Do you also want to delete them from the Archived Workflows database?');
                                break;
                            }
                        }
                    }

                    const succeeded = await performActionOnSelectedWorkflows(action.title, action.action, deleteArchived);

                    props.clearSelection();
                    if (succeeded) {
                        notifications.show({
                            content: `Performed '${action.title}' on selected workflows.`,
                            type: NotificationType.Success
                        });
                    }
                    props.loadWorkflows();
                },
                disabled: () => false
            } as WorkflowsOperation;
        });
    }, [props.selectedWorkflows]);

    async function deleteWorkflow(wf: Workflow, deleteArchived: boolean): Promise<boolean> {
        const {name, namespace, uid} = wf.metadata;
        try {
            if (!uid) {
                throw new Error('Workflow UID is missing');
            }
            // Persisted rows can still represent live workflows; identify the exact workflow by UID.
            await services.workflows.delete(name, namespace, uid);
        } catch (reason) {
            if (reason?.status !== 404) {
                notifications.show({
                    content: `Unable to delete workflow ${name} in the cluster: ${reason}`,
                    type: NotificationType.Error
                });
                return false;
            }
        }
        if (deleteArchived && isArchivedWorkflow(wf)) {
            try {
                await services.workflows.deleteArchived(uid, namespace);
            } catch (reason) {
                notifications.show({
                    content: `Unable to delete workflow ${name} in database: ${reason}`,
                    type: NotificationType.Error
                });
                return false;
            }
        }
        return true;
    }

    async function performActionOnSelectedWorkflows(title: string, action: WorkflowOperationAction, deleteArchived: boolean): Promise<boolean> {
        const selected = Array.from(props.selectedWorkflows.values());
        if (title === 'DELETE') {
            const results = await Promise.all(selected.map(wf => deleteWorkflow(wf, deleteArchived)));
            return results.every(Boolean);
        }
        await Promise.all(
            selected.map(wf =>
                action(wf).catch(reason => {
                    notifications.show({
                        content: `Unable to ${title} workflow: ${reason.content.toString()}`,
                        type: NotificationType.Error
                    });
                })
            )
        );
        return true;
    }
    return (
        <div className={`workflows-toolbar ${numberSelected === 0 ? 'hidden' : ''}`}>
            <div className='workflows-toolbar__count'>
                {numberSelected === 0 ? 'No' : numberSelected}
                &nbsp;workflow{numberSelected === 1 ? '' : 's'} selected
            </div>
            <div className='workflows-toolbar__actions'>
                {operations.map(operation => {
                    return (
                        <button
                            key={operation.title}
                            onClick={operation.action}
                            className={`workflows-toolbar__actions--${operation.title} workflows-toolbar__actions--action`}
                            disabled={numberSelected === 0 || operation.isDisabled}>
                            <i className={operation.iconClassName} />
                            &nbsp;{operation.title}
                        </button>
                    );
                })}
            </div>
        </div>
    );
}
