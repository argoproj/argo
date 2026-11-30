import {Select} from 'argo-ui/src/components/select/select';
import React from 'react';

import {Parameter} from '../models';
import {Tooltip} from './tooltip';

export function getValueFromParameter(p: Parameter) {
    if (p.value === undefined) {
        return p.default;
    } else {
        return p.value;
    }
}

function compilePattern(pattern: string): RegExp | undefined {
    try {
        return new RegExp(pattern, 'u');
    } catch {
        // The server validates patterns with Go's RE2 syntax, which is not identical to JavaScript's.
        // If the browser can't compile a pattern, leave the check to the server.
        return undefined;
    }
}

/**
 * Returns an error message if the parameter's current value does not match its pattern, otherwise undefined.
 * Like the server, the match is unanchored, and a parameter without a value is not checked.
 */
export function getParameterValidationError(p: Parameter): string | undefined {
    if (!p.pattern) {
        return undefined;
    }
    const value = getValueFromParameter(p);
    if (value === undefined) {
        return undefined;
    }
    const regexp = compilePattern(p.pattern);
    if (regexp === undefined || regexp.test(value)) {
        return undefined;
    }
    return `Value must match the pattern ${p.pattern}`;
}

export function hasInvalidParameters(parameters: Parameter[]): boolean {
    return parameters.some(p => getParameterValidationError(p) !== undefined);
}

interface ParametersInputProps {
    parameters: Parameter[];
    onChange: (parameters: Parameter[]) => void;
}

export function ParametersInput(props: ParametersInputProps) {
    function onParameterChange(parameter: Parameter, value: string) {
        const newParameters: Parameter[] = props.parameters.map(p => ({
            ...p,
            value: p.name === parameter.name ? value : getValueFromParameter(p)
        }));
        props.onChange(newParameters);
    }

    function displaySelectFieldForEnumValues(parameter: Parameter) {
        return (
            <Select
                key={parameter.name}
                value={getValueFromParameter(parameter)}
                options={parameter.enum.map(value => ({
                    value,
                    title: value
                }))}
                onChange={e => onParameterChange(parameter, e.value)}
            />
        );
    }

    function displayInputFieldForSingleValue(parameter: Parameter, invalid: boolean) {
        return (
            <textarea
                className='argo-field'
                aria-label={parameter.name}
                aria-invalid={invalid}
                placeholder={parameter.pattern}
                value={getValueFromParameter(parameter)}
                onChange={e => onParameterChange(parameter, e.target.value)}
            />
        );
    }

    return (
        <>
            {props.parameters.map((parameter, index) => {
                const error = getParameterValidationError(parameter);
                return (
                    <div key={parameter.name + '_' + index} style={{marginBottom: 14}}>
                        <label>{parameter.name}</label>
                        {parameter.description && (
                            <Tooltip content={parameter.description}>
                                <i className='fa fa-question-circle' style={{marginLeft: 4}} />
                            </Tooltip>
                        )}
                        {(parameter.enum && displaySelectFieldForEnumValues(parameter)) || displayInputFieldForSingleValue(parameter, error !== undefined)}
                        {error && (
                            <small role='alert' className='status-icon--failed'>
                                <i className='fa fa-exclamation-circle' /> {error}
                            </small>
                        )}
                    </div>
                );
            })}
        </>
    );
}
